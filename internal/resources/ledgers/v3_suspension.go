package ledgers

import (
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const ledgerV3ResumePendingAnnotation = "formance.com/ledger-v3-resume-pending"

// disableLedger preserves every Ledger v3 identity and TLS resource. Ledger v2
// workloads retain their historical cleanup; a concurrent v3 preview Cluster
// is suspended instead of deleted.
func disableLedger(ctx core.Context, stack *v1beta1.Stack, options *core.ReconcilerOptions[*v1beta1.Ledger], ledger *v1beta1.Ledger) error {
	ledger.GetConditions().Delete(v1beta1.ConditionTypeMatch(ledgerV3SuspendedCondition))
	if err := deleteNonDurableLedgerObjects(ctx, ledger, options.Owns); err != nil {
		return err
	}
	if !ledgerV3ClusterAvailable {
		clearDisabledLedgerV3Readiness(ledger)
		return nil
	}
	cluster, exists, err := getV3Cluster(ctx, stack)
	if err != nil {
		return err
	}
	if !exists {
		clearDisabledLedgerV3Readiness(ledger)
		return nil
	}
	readopted, err := ensureV3ClusterOwnership(ctx, ledger, cluster)
	if readopted {
		message := "waiting for Ledger v3 Cluster owner re-adoption"
		if err != nil {
			message = err.Error()
		}
		setDisabledLedgerV3Condition(ledger, cluster, "Suspending", message)
		if err != nil {
			return err
		}
		return core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster owner re-adoption")
	}
	if err != nil {
		setDisabledLedgerV3Condition(ledger, cluster, "OwnershipFailed", err.Error())
		return err
	}
	if !cluster.GetDeletionTimestamp().IsZero() {
		err := core.NewPendingError().WithMessage("Ledger v3 Cluster is deleting; reversible suspension is unavailable")
		setDisabledLedgerV3Condition(ledger, cluster, "ClusterDeleting", err.Error())
		return err
	}
	if err := setV3ClusterDisabled(ctx, cluster, true); err != nil {
		if apierrors.IsConflict(err) {
			setDisabledLedgerV3Condition(ledger, cluster, "Suspending", "waiting for a concurrent Ledger v3 Cluster update")
			return core.NewPendingError().WithMessage("waiting for a concurrent Ledger v3 Cluster update")
		}
		setDisabledLedgerV3Condition(ledger, cluster, "SuspensionRequestFailed", err.Error())
		return err
	}
	setDisabledLedgerV3Condition(ledger, cluster, "Suspending", "waiting for Ledger v3 Cluster to suspend")
	// Keep the Cluster, Issuer and Certificate so the original Raft identity,
	// retained volumes, and TLS trust root survive the disabled interval.
	phase, _, err := unstructured.NestedString(cluster.Object, "status", "phase")
	if err != nil {
		return err
	}
	observed, _, err := unstructured.NestedInt64(cluster.Object, "status", "observedGeneration")
	if err != nil {
		return err
	}
	if phase != "Suspended" || cluster.GetGeneration() != observed {
		return core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster to suspend")
	}
	// Serving readiness is not applicable while the Stack is disabled. A True
	// suspension condition records the completed lifecycle transition without
	// keeping Ledger.status.ready pending throughout the disabled interval.
	clearDisabledLedgerV3Readiness(ledger)
	ledger.GetConditions().AppendOrReplace(v1beta1.Condition{
		Type:               ledgerV3SuspendedCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: ledger.GetGeneration(),
		LastTransitionTime: metav1.Now(),
		Reason:             "Suspended",
		Message:            "Ledger v3 Cluster is suspended",
	}, v1beta1.ConditionTypeMatch(ledgerV3SuspendedCondition))
	return nil
}

func clearDisabledLedgerV3Readiness(ledger *v1beta1.Ledger) {
	ledger.GetConditions().Delete(v1beta1.ConditionTypeMatch(ledgerV3ClusterReadyCondition))
	ledger.GetConditions().Delete(v1beta1.ConditionTypeMatch(ledgerV3PreviewReadyCondition))
}

func setDisabledLedgerV3Condition(ledger *v1beta1.Ledger, cluster *unstructured.Unstructured, reason, message string) {
	if isLedgerV3Preview(cluster) {
		setLedgerV3PreviewCondition(ledger, metav1.ConditionFalse, reason, message)
	} else {
		setLedgerV3Condition(ledger, metav1.ConditionFalse, reason, message)
	}
}

func deleteNonDurableLedgerObjects(ctx core.Context, ledger *v1beta1.Ledger, owns map[client.Object][]builder.OwnsOption) error {
	var removable []client.Object
	for object := range owns {
		if _, durable := object.(v1beta1.Resource); durable {
			continue
		}
		gvk := object.GetObjectKind().GroupVersionKind()
		if gvk == ledgerV3ClusterGVK || gvk == ledgerV3IssuerGVK || gvk == ledgerV3CertificateGVK {
			continue
		}
		removable = append(removable, object)
	}
	return core.DeleteOwnedObjects(ctx, ledger, removable...)
}

func setV3ClusterDisabled(ctx core.Context, cluster *unstructured.Unstructured, disabled bool) error {
	current, _, err := unstructured.NestedBool(cluster.Object, "spec", "disabled")
	if err != nil {
		return fmt.Errorf("reading Ledger v3 suspension request: %w", err)
	}
	if current == disabled {
		return nil
	}
	before := cluster.DeepCopy()
	if err := unstructured.SetNestedField(cluster.Object, disabled, "spec", "disabled"); err != nil {
		return err
	}
	if err := ctx.GetClient().Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	// The API server can silently prune this field when the installed CRD is old.
	persisted := newV3Cluster()
	if err := ctx.GetAPIReader().Get(ctx, types.NamespacedName{Namespace: cluster.GetNamespace(), Name: cluster.GetName()}, persisted); err != nil {
		return err
	}
	if persisted.GetUID() != before.GetUID() {
		return fmt.Errorf("Ledger v3 Cluster UID changed while updating suspension")
	}
	got, present, err := unstructured.NestedBool(persisted.Object, "spec", "disabled")
	if err != nil {
		return err
	}
	if disabled && !present || present && got != disabled {
		return fmt.Errorf("installed Ledger Cluster CRD does not support suspension: spec.disabled was not persisted")
	}
	cluster.Object = persisted.Object
	return nil
}

// resumeV3Cluster keeps the old image, replica count and template pinned
// until the Ledger operator has started and verified all retained members.
func resumeV3Cluster(ctx core.Context, stack *v1beta1.Stack, ledger *v1beta1.Ledger, tlsReady bool) (bool, error) {
	if !ledgerV3ClusterAvailable {
		return false, nil
	}
	cluster, exists, err := getV3Cluster(ctx, stack)
	if err != nil || !exists {
		return false, err
	}
	phase, _, err := unstructured.NestedString(cluster.Object, "status", "suspension", "phase")
	if err != nil {
		return false, err
	}
	disabled, _, err := unstructured.NestedBool(cluster.Object, "spec", "disabled")
	if err != nil {
		return false, err
	}
	marked := cluster.GetAnnotations()[ledgerV3ResumePendingAnnotation] != ""
	if !disabled && !marked && (phase == "" || phase == "Running") {
		return false, nil
	}
	readopted, err := ensureV3ClusterOwnership(ctx, ledger, cluster)
	if readopted {
		if err != nil {
			return true, err
		}
		return true, core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster owner re-adoption")
	}
	if err != nil {
		return false, err
	}
	clusterPhase, _, err := unstructured.NestedString(cluster.Object, "status", "phase")
	if err != nil {
		return false, err
	}
	if !disabled && (phase == "Running" || phase == "" && clusterPhase == "Running") {
		observed, _, err := unstructured.NestedInt64(cluster.Object, "status", "observedGeneration")
		if err != nil {
			return false, fmt.Errorf("reading Ledger v3 Cluster observed generation: %w", err)
		}
		if observed != cluster.GetGeneration() {
			return true, core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster to observe the resumed generation")
		}
		before := cluster.DeepCopy()
		annotations := cluster.GetAnnotations()
		delete(annotations, ledgerV3ResumePendingAnnotation)
		cluster.SetAnnotations(annotations)
		if err := ctx.GetClient().Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return true, core.NewPendingError().WithMessage("waiting for a concurrent Ledger v3 Cluster update")
			}
			return false, err
		}
		return true, core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster resume marker removal to be observed")
	}
	if !tlsReady {
		return true, core.NewPendingError().WithMessage("waiting for Ledger v3 TLS before restarting retained members")
	}
	if !marked {
		annotations := cluster.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[ledgerV3ResumePendingAnnotation] = "true"
		// Persist the marker before lifting disabled so a crash cannot lose the gate.
		before := cluster.DeepCopy()
		cluster.SetAnnotations(annotations)
		if err := ctx.GetClient().Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return true, core.NewPendingError().WithMessage("waiting for a concurrent Ledger v3 Cluster update")
			}
			return false, err
		}
	}
	if err := setV3ClusterDisabled(ctx, cluster, false); err != nil {
		if apierrors.IsConflict(err) {
			return true, core.NewPendingError().WithMessage("waiting for a concurrent Ledger v3 Cluster update")
		}
		return false, err
	}
	return true, core.NewPendingError().WithMessage("waiting for Ledger v3 Cluster to resume")
}

// ensureV3ClusterOwnership re-adopts only a Cluster previously controlled by
// the same Ledger name. A new reconcile must observe the patched owner before
// any suspension transition can proceed.
func ensureV3ClusterOwnership(ctx core.Context, ledger *v1beta1.Ledger, cluster *unstructured.Unstructured) (bool, error) {
	owned, err := core.HasControllerReference(ctx, ledger, cluster)
	if err != nil {
		return false, fmt.Errorf("checking Ledger v3 Cluster ownership: %w", err)
	}
	if owned {
		return false, nil
	}
	gvk, err := apiutil.GVKForObject(ledger, ctx.GetScheme())
	if err != nil {
		return false, err
	}
	controller := metav1.GetControllerOf(cluster)
	if controller == nil || controller.APIVersion != gvk.GroupVersion().String() || controller.Kind != gvk.Kind || controller.Name != ledger.GetName() || controller.BlockOwnerDeletion == nil || !*controller.BlockOwnerDeletion {
		return false, fmt.Errorf("Ledger v3 Cluster %s/%s is not controlled by Ledger %s", cluster.GetNamespace(), cluster.GetName(), ledger.GetName())
	}
	before := cluster.DeepCopy()
	references := cluster.GetOwnerReferences()
	for i := range references {
		if references[i].Controller != nil && *references[i].Controller {
			references[i].UID = ledger.GetUID()
			break
		}
	}
	cluster.SetOwnerReferences(references)
	if err := ctx.GetClient().Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return true, core.NewPendingError().WithMessage("waiting for a concurrent Ledger v3 Cluster update")
		}
		return false, err
	}
	return true, nil
}
