package stacks

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	. "github.com/formancehq/operator/v3/internal/core"
	"github.com/formancehq/operator/v3/internal/resources/settings"
)

// Retire the previous per-module ingress rules when reconciling existing Stacks.
var legacyNetworkPolicyNames = []string{
	"default-deny-ingress",
	"allow-from-gateway",
	"allow-ledger-v3-cluster",
	"allow-ledger-v3-preview-cluster",
	"allow-ledger-v2-from-v3",
	"allow-ledger-v3-from-connectivity",
}

const (
	appNameLabel = "app.kubernetes.io/name"
	// ledgerWorkerNetworkPolicyName restricts the Ledger v2 worker. The worker
	// always binds its unauthenticated gRPC Replication service on :8081, even
	// when the Operator does not expose it through a Service.
	ledgerWorkerNetworkPolicyName = "allow-ledger-worker-grpc"
	ledgerAPIAppName              = "ledger"
	ledgerWorkerAppName           = "ledger-worker"
	ledgerWorkerGRPCPort          = 8081
)

func reconcileNetworkPolicies(ctx Context, stack *v1beta1.Stack) error {
	enabled, err := settings.GetBoolOrFalse(ctx, stack.Name, "networkpolicies", "enabled")
	if err != nil {
		return err
	}
	if enabled {
		return createNetworkPolicies(ctx, stack)
	}
	return deleteNetworkPolicies(ctx, stack)
}

func createNetworkPolicies(ctx Context, stack *v1beta1.Stack) error {
	isolateLedgerWorker, err := stackHasLedger(ctx, stack)
	if err != nil {
		return err
	}

	// Install the worker exception before the local rule stops selecting the
	// worker, so the Ledger API never loses access to the worker.
	if isolateLedgerWorker {
		if err := createLedgerWorkerNetworkPolicy(ctx, stack); err != nil {
			return err
		}
	}

	// Selecting every pod isolates ingress by default. A PodSelector without a
	// NamespaceSelector allows only sources in the same Stack namespace. With a
	// Ledger, the worker is excluded and covered by its own rule instead:
	// NetworkPolicies are additive, so a narrower allow rule cannot restrict a
	// pod that this rule still selects.
	if _, _, err := CreateOrUpdate[*networkingv1.NetworkPolicy](ctx,
		types.NamespacedName{Namespace: stack.Name, Name: "allow-same-namespace"},
		func(np *networkingv1.NetworkPolicy) error {
			np.Spec = networkingv1.NetworkPolicySpec{
				PodSelector: sameNamespacePodSelector(isolateLedgerWorker),
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
				}},
			}
			return nil
		},
		WithController[*networkingv1.NetworkPolicy](ctx.GetScheme(), stack),
	); err != nil {
		return err
	}

	// Remove the worker exception only after the local rule selects every pod
	// again, so the worker is never left without an ingress policy.
	if !isolateLedgerWorker {
		if err := deleteNamedNetworkPolicies(ctx, stack, []string{ledgerWorkerNetworkPolicyName}); err != nil {
			return err
		}
	}

	// Cross-namespace and external callers must enter through the Gateway's
	// HTTP/gRPC listener. Its admin/metrics listener is not exposed by this rule.
	if _, _, err := CreateOrUpdate[*networkingv1.NetworkPolicy](ctx,
		types.NamespacedName{Namespace: stack.Name, Name: "allow-gateway-ingress"},
		func(np *networkingv1.NetworkPolicy) error {
			protocol := corev1.ProtocolTCP
			port := intstr.FromInt32(8080)
			np.Spec = networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					"app.kubernetes.io/name": "gateway",
				}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
				}},
			}
			return nil
		},
		WithController[*networkingv1.NetworkPolicy](ctx.GetScheme(), stack),
	); err != nil {
		return err
	}

	// Install both replacements before deleting the old rules to preserve local
	// access throughout an upgrade. Other controllers' policies are left intact.
	return deleteNamedNetworkPolicies(ctx, stack, legacyNetworkPolicyNames)
}

func deleteNetworkPolicies(ctx Context, stack *v1beta1.Stack) error {
	names := append([]string{"allow-same-namespace", "allow-gateway-ingress", ledgerWorkerNetworkPolicyName}, legacyNetworkPolicyNames...)
	return deleteNamedNetworkPolicies(ctx, stack, names)
}

// sameNamespacePodSelector returns the pods covered by allow-same-namespace.
// NotIn also matches pods without the label, so only the worker is excluded.
func sameNamespacePodSelector(excludeLedgerWorker bool) metav1.LabelSelector {
	if !excludeLedgerWorker {
		return metav1.LabelSelector{}
	}
	return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key:      appNameLabel,
		Operator: metav1.LabelSelectorOpNotIn,
		Values:   []string{ledgerWorkerAppName},
	}}}
}

// createLedgerWorkerNetworkPolicy allows only the Ledger API pods of the Stack
// to reach the worker gRPC port. The worker exposes no other inbound port: its
// telemetry is pushed over OTLP and it has no probes.
func createLedgerWorkerNetworkPolicy(ctx Context, stack *v1beta1.Stack) error {
	_, _, err := CreateOrUpdate[*networkingv1.NetworkPolicy](ctx,
		types.NamespacedName{Namespace: stack.Name, Name: ledgerWorkerNetworkPolicyName},
		func(np *networkingv1.NetworkPolicy) error {
			protocol := corev1.ProtocolTCP
			port := intstr.FromInt32(ledgerWorkerGRPCPort)
			np.Spec = networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					appNameLabel: ledgerWorkerAppName,
				}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{appNameLabel: ledgerAPIAppName},
					}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
				}},
			}
			return nil
		},
		WithController[*networkingv1.NetworkPolicy](ctx.GetScheme(), stack),
	)
	return err
}

// stackHasLedger reports whether the Stack has a Ledger, including one being
// deleted: its worker pods may still run until garbage collection removes them.
// A Ledger v3 or a Ledger v2 before v2.3 has no worker; the rule then selects
// no pod.
func stackHasLedger(ctx Context, stack *v1beta1.Stack) (bool, error) {
	ledgers := &v1beta1.LedgerList{}
	if err := ctx.GetClient().List(ctx, ledgers, client.MatchingFields{"stack": stack.Name}); err != nil {
		return false, err
	}
	return len(ledgers.Items) > 0, nil
}

func deleteNamedNetworkPolicies(ctx Context, stack *v1beta1.Stack, names []string) error {
	for _, name := range names {
		if err := DeleteIfExists[*networkingv1.NetworkPolicy](ctx, types.NamespacedName{
			Namespace: stack.Name,
			Name:      name,
		}); err != nil {
			return err
		}
	}
	return nil
}
