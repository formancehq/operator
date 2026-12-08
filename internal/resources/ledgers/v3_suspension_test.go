package ledgers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

type suspensionTestContext struct {
	context.Context
	client client.Client
	scheme *runtime.Scheme
}

type failingPatchClient struct {
	client.Client
	err error
}

type pruningDisabledClient struct{ client.Client }

type conflictingPatchClient struct{ client.Client }

func (c conflictingPatchClient) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return apierrors.NewConflict(schema.GroupResource{Group: ledgerV3ClusterGVK.Group, Resource: "clusters"}, "stack", errors.New("concurrent update"))
}

func (c pruningDisabledClient) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.PatchOption) error {
	if err := c.Client.Patch(ctx, object, patch, options...); err != nil {
		return err
	}
	cluster := newV3Cluster()
	if err := c.Client.Get(ctx, types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}, cluster); err != nil {
		return err
	}
	unstructured.RemoveNestedField(cluster.Object, "spec", "disabled")
	return c.Client.Update(ctx, cluster)
}

func (c failingPatchClient) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return c.err
}

func (c suspensionTestContext) GetClient() client.Client    { return c.client }
func (c suspensionTestContext) GetAPIReader() client.Reader { return c.client }
func (c suspensionTestContext) GetScheme() *runtime.Scheme  { return c.scheme }
func (c suspensionTestContext) GetPlatform() core.Platform  { return core.Platform{} }

func TestDisableLedgerWithoutClusterCapabilityCleansOnlyDisposableObjects(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = false
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	for _, gvk := range []schema.GroupVersionKind{ledgerV3ClusterGVK, ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}, Spec: v1beta1.StackSpec{Disabled: true}}
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}, Spec: v1beta1.LedgerSpec{StackDependency: v1beta1.StackDependency{Stack: stack.Name}}}
	setLedgerV3Condition(ledger, metav1.ConditionFalse, "TLSReconcileFailed", "stale failure")
	owner := ledgerClusterOwnerReference(ledger)
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: stack.Name, OwnerReferences: []metav1.OwnerReference{owner}}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{owner})
	cluster.Object["spec"] = map[string]any{"clusterID": "retained-id"}
	objects := []client.Object{deployment, cluster}
	for _, gvk := range []schema.GroupVersionKind{ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		resource := newLedgerV3Resource(gvk)
		resource.SetName("tls")
		resource.SetNamespace(stack.Name)
		resource.SetOwnerReferences([]metav1.OwnerReference{owner})
		objects = append(objects, resource)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{
		&appsv1.Deployment{}: nil, newV3Cluster(): nil,
		newLedgerV3Resource(ledgerV3IssuerGVK): nil, newLedgerV3Resource(ledgerV3CertificateGVK): nil,
	}}

	require.NoError(t, disableLedger(ctx, stack, options, ledger), "cleanup must not depend on resolving the module version")
	require.Nil(t, ledger.GetConditions().Get(ledgerV3ClusterReadyCondition))
	err := c.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace}, &appsv1.Deployment{})
	require.True(t, apierrors.IsNotFound(err), "v2 Deployment must be removed: %v", err)
	for _, object := range objects[1:] {
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: object.GetName(), Namespace: object.GetNamespace()}, object), "%T must remain", object)
	}
}

func TestDisableLedgerWithoutClusterRetainsTLSResources(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	for _, gvk := range []schema.GroupVersionKind{ledgerV3ClusterGVK, ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack", UID: "stack-uid"}, Spec: v1beta1.StackSpec{Disabled: true}}
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}, Spec: v1beta1.LedgerSpec{StackDependency: v1beta1.StackDependency{Stack: stack.Name}}}
	setLedgerV3PreviewCondition(ledger, metav1.ConditionFalse, "TLSReconcileFailed", "stale failure")
	owner := ledgerClusterOwnerReference(ledger)
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: stack.Name, OwnerReferences: []metav1.OwnerReference{owner}}}
	objects := []client.Object{deployment}
	for _, gvk := range []schema.GroupVersionKind{ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		resource := newLedgerV3Resource(gvk)
		resource.SetName("tls")
		resource.SetNamespace(stack.Name)
		resource.SetOwnerReferences([]metav1.OwnerReference{owner})
		objects = append(objects, resource)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{
		&appsv1.Deployment{}: nil, newV3Cluster(): nil,
		newLedgerV3Resource(ledgerV3IssuerGVK): nil, newLedgerV3Resource(ledgerV3CertificateGVK): nil,
	}}

	require.NoError(t, disableLedger(ctx, stack, options, ledger))
	require.Nil(t, ledger.GetConditions().Get(ledgerV3PreviewReadyCondition))
	err := c.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace}, &appsv1.Deployment{})
	require.True(t, apierrors.IsNotFound(err), "v2 Deployment must be removed: %v", err)
	for _, object := range objects[1:] {
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: object.GetName(), Namespace: object.GetNamespace()}, object), "%T must remain", object)
	}
}

func TestDisabledV3LedgerKeepsClusterUntilSuspended(t *testing.T) {
	for _, preview := range []bool{false, true} {
		t.Run(map[bool]string{false: "primary", true: "preview"}[preview], func(t *testing.T) {
			previous := ledgerV3ClusterAvailable
			ledgerV3ClusterAvailable = true
			t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
			scheme := runtime.NewScheme()
			require.NoError(t, v1beta1.AddToScheme(scheme))
			scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
			stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}, Spec: v1beta1.StackSpec{Disabled: true}}
			ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
			cluster := newV3Cluster()
			cluster.SetName("stack")
			cluster.SetNamespace("stack")
			cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
			if preview {
				cluster.SetLabels(map[string]string{ledgerV3PreviewLabel: "true"})
			}
			cluster.Object["spec"] = map[string]any{"clusterID": "original-id", "replicas": int64(3)}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
			options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{}}

			controller := core.ForObjectController[*v1beta1.Ledger](func(ctx core.Context, options *core.ReconcilerOptions[*v1beta1.Ledger], ledger *v1beta1.Ledger) error {
				return disableLedger(ctx, stack, options, ledger)
			})
			err := controller(ctx, options, ledger)
			require.Error(t, err)
			require.False(t, ledger.IsReady())
			readyCondition := ledgerV3ClusterReadyCondition
			if preview {
				readyCondition = ledgerV3PreviewReadyCondition
			}
			require.Equal(t, "Suspending", ledger.GetConditions().Get(readyCondition).Reason)
			got, exists, err := getV3Cluster(ctx, stack)
			require.NoError(t, err)
			require.True(t, exists)
			require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])
			suspended, _, err := unstructured.NestedBool(got.Object, "spec", "disabled")
			require.NoError(t, err)
			require.True(t, suspended)

			got.Object["status"] = map[string]any{"phase": "Suspended", "observedGeneration": got.GetGeneration()}
			require.NoError(t, c.Update(ctx, got))
			require.NoError(t, controller(ctx, options, ledger))
			require.True(t, ledger.IsReady())
			require.Nil(t, ledger.GetConditions().Get(ledgerV3ClusterReadyCondition))
			require.Nil(t, ledger.GetConditions().Get(ledgerV3PreviewReadyCondition))
			require.Equal(t, metav1.ConditionTrue, ledger.GetConditions().Get(ledgerV3SuspendedCondition).Status)
			got.Object["status"] = map[string]any{"phase": "Running", "observedGeneration": got.GetGeneration()}
			require.NoError(t, c.Update(ctx, got))
			require.Error(t, controller(ctx, options, ledger))
			require.Nil(t, ledger.GetConditions().Get(ledgerV3SuspendedCondition))
			require.False(t, ledger.IsReady())
			got, _, err = getV3Cluster(ctx, stack)
			require.NoError(t, err)
			require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])
		})
	}
}

func TestDisabledV3LedgerRejectsCRDPruningDisabled(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	cluster := newV3Cluster()
	cluster.SetName("stack")
	cluster.SetNamespace("stack")
	cluster.Object["spec"] = map[string]any{"clusterID": "original-id"}
	c := pruningDisabledClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()}
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	require.ErrorContains(t, setV3ClusterDisabled(ctx, cluster, true), "CRD does not support suspension")
}

func TestResumeV3ClusterAcceptsOmittedDisabledField(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	cluster := newV3Cluster()
	cluster.SetName("stack")
	cluster.SetNamespace("stack")
	cluster.Object["spec"] = map[string]any{"disabled": true, "clusterID": "original-id"}
	c := pruningDisabledClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()}
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	require.NoError(t, setV3ClusterDisabled(ctx, cluster, false))
}

func TestOwnerReadoptionConflictReportsConcurrentUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "new-uid"}}
	oldLedger := ledger.DeepCopy()
	oldLedger.UID = "old-uid"
	cluster := newV3Cluster()
	cluster.SetName("stack")
	cluster.SetNamespace("stack")
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(oldLedger)})
	cluster.Object["spec"] = map[string]any{"disabled": true}
	cluster.Object["status"] = map[string]any{"phase": "Suspended", "suspension": map[string]any{"phase": "Suspended"}}
	c := conflictingPatchClient{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()}
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	readopted, err := ensureV3ClusterOwnership(ctx, ledger, cluster)
	require.True(t, readopted)
	require.ErrorContains(t, err, "concurrent Ledger v3 Cluster update")
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{}}
	err = disableLedger(ctx, stack, options, ledger)
	require.ErrorContains(t, err, "concurrent Ledger v3 Cluster update")
	require.Equal(t, "Suspending", ledger.GetConditions().Get(ledgerV3ClusterReadyCondition).Reason)
	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.ErrorContains(t, err, "concurrent Ledger v3 Cluster update")
}

func TestDisableLedgerCleansV2WhilePreviewSuspensionIsPending(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, gvk := range []schema.GroupVersionKind{ledgerV3ClusterGVK, ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}, Spec: v1beta1.StackSpec{Disabled: true}}
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}, Spec: v1beta1.LedgerSpec{StackDependency: v1beta1.StackDependency{Stack: stack.Name}}}
	owner := metav1.OwnerReference{APIVersion: "formance.com/v1beta1", Kind: "Ledger", Name: ledger.Name, UID: ledger.UID, Controller: new(true), BlockOwnerDeletion: new(true)}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{owner})
	cluster.Object["spec"] = map[string]any{"clusterID": "original-id", "replicas": int64(3)}
	objects := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: stack.Name, OwnerReferences: []metav1.OwnerReference{owner}}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: stack.Name, OwnerReferences: []metav1.OwnerReference{owner}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: stack.Name, OwnerReferences: []metav1.OwnerReference{owner}}},
	}
	options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{
		&appsv1.Deployment{}: nil, &batchv1.Job{}: nil, &corev1.Service{}: nil,
		newV3Cluster(): nil, newLedgerV3Resource(ledgerV3IssuerGVK): nil, newLedgerV3Resource(ledgerV3CertificateGVK): nil,
	}}
	for _, gvk := range []schema.GroupVersionKind{ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		resource := newLedgerV3Resource(gvk)
		resource.SetName("tls")
		resource.SetNamespace(stack.Name)
		resource.SetOwnerReferences([]metav1.OwnerReference{owner})
		objects = append(objects, resource)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, cluster)...).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}

	require.Error(t, disableLedger(ctx, stack, options, ledger), "preview suspension must still be pending")
	for _, object := range objects[:3] {
		err := c.Get(ctx, types.NamespacedName{Name: object.GetName(), Namespace: object.GetNamespace()}, object)
		require.True(t, apierrors.IsNotFound(err), "%T must be removed before preview suspension: %v", object, err)
	}
	for _, object := range objects[3:] {
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: object.GetName(), Namespace: object.GetNamespace()}, object))
	}
	got, exists, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])
}

func TestResumeV3ClusterOnlyClearsSuspendFlag(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	cluster := newV3Cluster()
	cluster.SetName("stack")
	cluster.SetNamespace("stack")
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": true, "clusterID": "original-id", "replicas": int64(3)}
	cluster.Object["status"] = map[string]any{"phase": "Suspended", "suspension": map[string]any{"phase": "Suspended"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.Error(t, err)
	got, _, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	suspend, _, err := unstructured.NestedBool(got.Object, "spec", "disabled")
	require.NoError(t, err)
	require.False(t, suspend)
	require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])
}

func TestResumeV3ClusterPatchFailureIsNotPending(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": true, "clusterID": "original-id"}
	patchErr := errors.New("patch unavailable")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: failingPatchClient{Client: c, err: patchErr}, scheme: scheme}

	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.False(t, waiting)
	require.ErrorIs(t, err, patchErr)
	got, exists, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.True(t, exists)
	disabled, _, err := unstructured.NestedBool(got.Object, "spec", "disabled")
	require.NoError(t, err)
	require.True(t, disabled)
}

func TestResumeV3ClusterWaitsForObservedGenerationBeforeReleasingPinnedSpec(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetGeneration(4)
	cluster.SetAnnotations(map[string]string{ledgerV3ResumePendingAnnotation: "true"})
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": false, "clusterID": "original-id", "image": map[string]any{"tag": "pinned"}}
	cluster.Object["status"] = map[string]any{"phase": "Running", "observedGeneration": int64(3), "suspension": map[string]any{"phase": "Running"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}

	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.ErrorContains(t, err, "observe the resumed generation")
	got, _, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.Equal(t, "pinned", got.Object["spec"].(map[string]any)["image"].(map[string]any)["tag"])
	require.Equal(t, int64(4), got.GetGeneration())

	got.Object["status"].(map[string]any)["observedGeneration"] = int64(4)
	got.Object["status"].(map[string]any)["suspension"] = map[string]any{"phase": ""}
	require.NoError(t, c.Update(ctx, got))
	waiting, err = resumeV3Cluster(ctx, stack, ledger, true)
	require.ErrorContains(t, err, "marker removal")
	require.True(t, waiting)
	got, _, err = getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.Empty(t, got.GetAnnotations()[ledgerV3ResumePendingAnnotation])
	waiting, err = resumeV3Cluster(ctx, stack, ledger, true)
	require.NoError(t, err)
	require.False(t, waiting)
}

func TestResumeV3ClusterDoesNotGateOrdinaryRunningUpdate(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetGeneration(4)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": false}
	cluster.Object["status"] = map[string]any{"phase": "Running", "observedGeneration": int64(3), "suspension": map[string]any{"phase": "Running"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.NoError(t, err)
	require.False(t, waiting)
}

func TestResumeV3ClusterAllowsOrdinaryOwnerReadoption(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "new-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(&v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: ledger.Name, UID: "old-uid"}})})
	cluster.Object["spec"] = map[string]any{"disabled": false}
	cluster.Object["status"] = map[string]any{"phase": "Running", "suspension": map[string]any{"phase": "Running"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.NoError(t, err)
	require.False(t, waiting)
}

func TestResumeV3ClusterReadoptsSuspendedClusterAfterLedgerRecreation(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "new-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetUID("retained-cluster-uid")
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(&v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: ledger.Name, UID: "old-uid"}})})
	cluster.Object["spec"] = map[string]any{"disabled": true, "clusterID": "original-id"}
	cluster.Object["status"] = map[string]any{"phase": "Suspended", "suspension": map[string]any{"phase": "Suspended"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}

	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.ErrorContains(t, err, "owner re-adoption")
	got, exists, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, types.UID("retained-cluster-uid"), got.GetUID())
	require.Equal(t, types.UID("new-uid"), metav1.GetControllerOf(got).UID)
	require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])

	waiting, err = resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.ErrorContains(t, err, "to resume")
	got, exists, err = getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.True(t, exists)
	disabled, _, err := unstructured.NestedBool(got.Object, "spec", "disabled")
	require.NoError(t, err)
	require.False(t, disabled)
	require.Equal(t, types.UID("retained-cluster-uid"), got.GetUID())
	require.Equal(t, "original-id", got.Object["spec"].(map[string]any)["clusterID"])
}

func TestResumeV3ClusterGatesExternallyEnabledSuspendedCluster(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": false}
	cluster.Object["status"] = map[string]any{"phase": "Suspended", "suspension": map[string]any{"phase": "Suspended"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.True(t, waiting)
	require.ErrorContains(t, err, "waiting for Ledger v3 Cluster to resume")
	got, _, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	require.Equal(t, "true", got.GetAnnotations()[ledgerV3ResumePendingAnnotation])
}

func TestResumeV3ClusterDoesNotGateNewClusterOnObservedGeneration(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetGeneration(1)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(ledger)})
	cluster.Object["spec"] = map[string]any{"disabled": false, "clusterID": "original-id"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}

	waiting, err := resumeV3Cluster(ctx, stack, ledger, true)
	require.NoError(t, err)
	require.False(t, waiting)
}

func ledgerClusterOwnerReference(ledger *v1beta1.Ledger) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "formance.com/v1beta1", Kind: "Ledger", Name: ledger.Name, UID: ledger.UID, Controller: new(true), BlockOwnerDeletion: new(true)}
}

func TestSuspensionRejectsForeignV3Cluster(t *testing.T) {
	previous := ledgerV3ClusterAvailable
	ledgerV3ClusterAvailable = true
	t.Cleanup(func() { ledgerV3ClusterAvailable = previous })
	scheme := runtime.NewScheme()
	require.NoError(t, v1beta1.AddToScheme(scheme))
	scheme.AddKnownTypeWithName(ledgerV3ClusterGVK, &unstructured.Unstructured{})
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}, Spec: v1beta1.StackSpec{Disabled: true}}
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	foreign := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "foreign", UID: "foreign-uid"}}
	cluster := newV3Cluster()
	cluster.SetName(stack.Name)
	cluster.SetNamespace(stack.Name)
	cluster.SetOwnerReferences([]metav1.OwnerReference{ledgerClusterOwnerReference(foreign)})
	cluster.Object["spec"] = map[string]any{"disabled": false, "clusterID": "foreign-id"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	ctx := suspensionTestContext{Context: t.Context(), client: c, scheme: scheme}
	options := &core.ReconcilerOptions[*v1beta1.Ledger]{Owns: map[client.Object][]builder.OwnsOption{}}

	err := disableLedger(ctx, stack, options, ledger)
	require.ErrorContains(t, err, "not controlled by Ledger")
	require.Equal(t, "OwnershipFailed", ledger.GetConditions().Get(ledgerV3ClusterReadyCondition).Reason)
	got, _, err := getV3Cluster(ctx, stack)
	require.NoError(t, err)
	disabled, _, err := unstructured.NestedBool(got.Object, "spec", "disabled")
	require.NoError(t, err)
	require.False(t, disabled)

	got.Object["spec"].(map[string]any)["disabled"] = true
	require.NoError(t, c.Update(ctx, got))
	_, err = resumeV3Cluster(ctx, stack, ledger, true)
	require.ErrorContains(t, err, "not controlled by Ledger")
	got, _, err = getV3Cluster(ctx, stack)
	require.NoError(t, err)
	disabled, _, err = unstructured.NestedBool(got.Object, "spec", "disabled")
	require.NoError(t, err)
	require.True(t, disabled)
}
