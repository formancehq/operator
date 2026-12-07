package stacks

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

// networkPolicyMockContext is a core.Context backed by a fake client and a real
// scheme, so createNetworkPolicies can render policies without a live cluster.
type networkPolicyMockContext struct {
	context.Context
	client client.Client
	scheme *runtime.Scheme
}

func (c *networkPolicyMockContext) GetClient() client.Client    { return c.client }
func (c *networkPolicyMockContext) GetScheme() *runtime.Scheme  { return c.scheme }
func (c *networkPolicyMockContext) GetAPIReader() client.Reader { return c.client }
func (c *networkPolicyMockContext) GetPlatform() core.Platform  { return core.Platform{} }

func newNetworkPolicyMockContext(t *testing.T, objects ...client.Object) core.Context {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, networkingv1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	kubernetesClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		// The manager indexes every stack dependent on "stack"; the fake client
		// needs the same index to resolve the Stack's Ledger.
		WithIndex(&v1beta1.Ledger{}, "stack", func(object client.Object) []string {
			return []string{object.(*v1beta1.Ledger).Spec.Stack}
		}).
		Build()
	return &networkPolicyMockContext{
		Context: context.Background(),
		scheme:  scheme,
		client:  kubernetesClient,
	}
}

func loadNetworkPolicy(t *testing.T, ctx core.Context, namespace, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	np := &networkingv1.NetworkPolicy{}
	require.NoError(t, ctx.GetClient().Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, np))
	return np
}

func TestCreateNetworkPolicies_IsolatesStackIngress(t *testing.T) {
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "test-stack", UID: "stack-uid"}}
	ctx := newNetworkPolicyMockContext(t)
	require.NoError(t, createNetworkPolicies(ctx, stack))

	local := loadNetworkPolicy(t, ctx, stack.Name, "allow-same-namespace")
	require.Equal(t, metav1.LabelSelector{}, local.Spec.PodSelector)
	require.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, local.Spec.PolicyTypes)
	require.Len(t, local.Spec.Ingress, 1)
	require.Empty(t, local.Spec.Ingress[0].Ports)
	require.Len(t, local.Spec.Ingress[0].From, 1)
	peer := local.Spec.Ingress[0].From[0]
	// An empty namespace selector would allow every namespace. It must be nil.
	require.Nil(t, peer.NamespaceSelector)
	require.Equal(t, &metav1.LabelSelector{}, peer.PodSelector)
	require.Nil(t, peer.IPBlock)
	require.Empty(t, local.Spec.Egress)
	require.True(t, metav1.IsControlledBy(local, stack))

	gateway := loadNetworkPolicy(t, ctx, stack.Name, "allow-gateway-ingress")
	require.Equal(t, metav1.LabelSelector{MatchLabels: map[string]string{
		"app.kubernetes.io/name": "gateway",
	}}, gateway.Spec.PodSelector)
	require.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, gateway.Spec.PolicyTypes)
	require.Len(t, gateway.Spec.Ingress, 1)
	require.Empty(t, gateway.Spec.Ingress[0].From)
	require.Len(t, gateway.Spec.Ingress[0].Ports, 1)
	require.Equal(t, "TCP", string(*gateway.Spec.Ingress[0].Ports[0].Protocol))
	require.Equal(t, 8080, gateway.Spec.Ingress[0].Ports[0].Port.IntValue())
	require.Empty(t, gateway.Spec.Egress)
	require.True(t, metav1.IsControlledBy(gateway, stack))

	policies := &networkingv1.NetworkPolicyList{}
	require.NoError(t, ctx.GetClient().List(ctx, policies, client.InNamespace(stack.Name)))
	require.Len(t, policies.Items, 2)
	// Repeated reconciliation is idempotent.
	require.NoError(t, createNetworkPolicies(ctx, stack))
	require.NoError(t, ctx.GetClient().List(ctx, policies, client.InNamespace(stack.Name)))
	require.Len(t, policies.Items, 2)
}

func TestNetworkPolicies_UpgradeAndDisable(t *testing.T) {
	historicalNames := []string{
		"default-deny-ingress", "allow-from-gateway", "allow-ledger-v3-cluster",
		"allow-ledger-v3-preview-cluster", "allow-ledger-v2-from-v3", "allow-ledger-v3-from-connectivity",
	}
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "upgrade", false: "disable"}[enabled], func(t *testing.T) {
			stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "test-stack", UID: "stack-uid"}}
			var objects []client.Object
			// Include every historical rule, the existing unrestricted Gateway rule,
			// and the new local rule to cover both upgrade and disable reconciliation.
			names := append([]string{"allow-same-namespace", "allow-gateway-ingress", ledgerWorkerNetworkPolicyName}, historicalNames...)
			for _, name := range names {
				objects = append(objects, &networkingv1.NetworkPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: stack.Name},
					Spec: networkingv1.NetworkPolicySpec{
						PodSelector: metav1.LabelSelector{},
						PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
						Ingress:     []networkingv1.NetworkPolicyIngressRule{{}},
					},
				})
			}
			unrelated := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "custom-egress", Namespace: stack.Name},
				Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}}}
			otherStack := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow-from-gateway", Namespace: "other-stack"}}
			objects = append(objects, unrelated, otherStack)
			ctx := newNetworkPolicyMockContext(t, objects...)
			if enabled {
				require.NoError(t, createNetworkPolicies(ctx, stack))
				gateway := loadNetworkPolicy(t, ctx, stack.Name, "allow-gateway-ingress")
				require.Len(t, gateway.Spec.Ingress[0].Ports, 1)
				require.Equal(t, 8080, gateway.Spec.Ingress[0].Ports[0].Port.IntValue())
				local := loadNetworkPolicy(t, ctx, stack.Name, "allow-same-namespace")
				require.Len(t, local.Spec.Ingress[0].From, 1)
			} else {
				require.NoError(t, deleteNetworkPolicies(ctx, stack))
				require.NoError(t, deleteNetworkPolicies(ctx, stack))
			}
			for _, name := range historicalNames {
				err := ctx.GetClient().Get(ctx, types.NamespacedName{Namespace: stack.Name, Name: name}, &networkingv1.NetworkPolicy{})
				require.True(t, apierrors.IsNotFound(err), "legacy policy %s remains: %v", name, err)
			}
			policies := &networkingv1.NetworkPolicyList{}
			require.NoError(t, ctx.GetClient().List(ctx, policies, client.InNamespace(stack.Name)))
			want := 1
			if enabled {
				want = 3
			}
			require.Len(t, policies.Items, want)
			require.Equal(t, unrelated.Spec, loadNetworkPolicy(t, ctx, stack.Name, unrelated.Name).Spec)
			require.Equal(t, otherStack.Spec, loadNetworkPolicy(t, ctx, otherStack.Namespace, otherStack.Name).Spec)
		})
	}
}

func newLedger(stackName string) *v1beta1.Ledger {
	return &v1beta1.Ledger{
		ObjectMeta: metav1.ObjectMeta{Name: stackName + "-ledger"},
		Spec: v1beta1.LedgerSpec{
			StackDependency: v1beta1.StackDependency{Stack: stackName},
		},
	}
}

// selects reports whether a policy pod selector matches a pod with these labels.
func selects(t *testing.T, selector metav1.LabelSelector, podLabels map[string]string) bool {
	t.Helper()
	s, err := metav1.LabelSelectorAsSelector(&selector)
	require.NoError(t, err)
	return s.Matches(labels.Set(podLabels))
}

func TestCreateNetworkPolicies_RestrictsLedgerWorkerGRPC(t *testing.T) {
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "test-stack", UID: "stack-uid"}}
	// A Ledger of another Stack must not change this Stack's policies.
	otherLedger := newLedger("other-stack")
	ctx := newNetworkPolicyMockContext(t, newLedger(stack.Name), otherLedger)
	require.NoError(t, createNetworkPolicies(ctx, stack))

	worker := map[string]string{"app.kubernetes.io/name": "ledger-worker"}
	api := map[string]string{"app.kubernetes.io/name": "ledger"}
	gateway := map[string]string{"app.kubernetes.io/name": "gateway"}
	preview := map[string]string{"app.kubernetes.io/name": "ledger-v3-preview"}
	unlabeled := map[string]string{}

	// The local rule must stop selecting the worker, or its allow-all ingress
	// from the namespace would still apply: NetworkPolicies are additive.
	local := loadNetworkPolicy(t, ctx, stack.Name, "allow-same-namespace")
	require.False(t, selects(t, local.Spec.PodSelector, worker))
	for _, pod := range []map[string]string{api, gateway, preview, unlabeled} {
		require.True(t, selects(t, local.Spec.PodSelector, pod), "pod %v left without the local rule", pod)
	}
	require.Equal(t, []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}, local.Spec.Ingress[0].From)
	require.True(t, metav1.IsControlledBy(local, stack))

	np := loadNetworkPolicy(t, ctx, stack.Name, ledgerWorkerNetworkPolicyName)
	require.True(t, metav1.IsControlledBy(np, stack))
	require.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, np.Spec.PolicyTypes)
	require.Empty(t, np.Spec.Egress)
	require.True(t, selects(t, np.Spec.PodSelector, worker))
	for _, pod := range []map[string]string{api, gateway, preview, unlabeled} {
		require.False(t, selects(t, np.Spec.PodSelector, pod), "worker rule selects pod %v", pod)
	}
	require.Len(t, np.Spec.Ingress, 1)
	require.Len(t, np.Spec.Ingress[0].Ports, 1)
	require.Equal(t, corev1.ProtocolTCP, *np.Spec.Ingress[0].Ports[0].Protocol)
	require.Equal(t, 8081, np.Spec.Ingress[0].Ports[0].Port.IntValue())
	require.Len(t, np.Spec.Ingress[0].From, 1)
	peer := np.Spec.Ingress[0].From[0]
	// Only Ledger API pods of the same namespace: no namespace selector, no IP block.
	require.Nil(t, peer.NamespaceSelector)
	require.Nil(t, peer.IPBlock)
	require.NotNil(t, peer.PodSelector)
	require.True(t, selects(t, *peer.PodSelector, api))
	for _, pod := range []map[string]string{worker, gateway, preview, unlabeled} {
		require.False(t, selects(t, *peer.PodSelector, pod), "worker rule admits pod %v", pod)
	}

	policies := &networkingv1.NetworkPolicyList{}
	require.NoError(t, ctx.GetClient().List(ctx, policies, client.InNamespace(stack.Name)))
	require.Len(t, policies.Items, 3)
	require.NoError(t, createNetworkPolicies(ctx, stack))
	require.NoError(t, ctx.GetClient().List(ctx, policies, client.InNamespace(stack.Name)))
	require.Len(t, policies.Items, 3)
}

func TestCreateNetworkPolicies_LedgerWorkerRuleFollowsLedger(t *testing.T) {
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "test-stack", UID: "stack-uid"}}
	ctx := newNetworkPolicyMockContext(t)
	require.NoError(t, createNetworkPolicies(ctx, stack))
	err := ctx.GetClient().Get(ctx, types.NamespacedName{Namespace: stack.Name, Name: ledgerWorkerNetworkPolicyName}, &networkingv1.NetworkPolicy{})
	require.True(t, apierrors.IsNotFound(err), "worker rule created without a Ledger: %v", err)

	ledger := newLedger(stack.Name)
	ledger.Finalizers = []string{"formance.com/test"}
	require.NoError(t, ctx.GetClient().Create(ctx, ledger))
	require.NoError(t, createNetworkPolicies(ctx, stack))
	loadNetworkPolicy(t, ctx, stack.Name, ledgerWorkerNetworkPolicyName)
	local := loadNetworkPolicy(t, ctx, stack.Name, "allow-same-namespace")
	require.False(t, selects(t, local.Spec.PodSelector, map[string]string{"app.kubernetes.io/name": "ledger-worker"}))

	// The worker may still run while the Ledger is being deleted.
	require.NoError(t, ctx.GetClient().Delete(ctx, ledger))
	require.NoError(t, createNetworkPolicies(ctx, stack))
	loadNetworkPolicy(t, ctx, stack.Name, ledgerWorkerNetworkPolicyName)

	// Removing the Ledger restores the original local rule and drops the worker rule.
	require.NoError(t, ctx.GetClient().Get(ctx, types.NamespacedName{Name: ledger.Name}, ledger))
	ledger.Finalizers = nil
	require.NoError(t, ctx.GetClient().Update(ctx, ledger))
	require.NoError(t, createNetworkPolicies(ctx, stack))
	err = ctx.GetClient().Get(ctx, types.NamespacedName{Namespace: stack.Name, Name: ledgerWorkerNetworkPolicyName}, &networkingv1.NetworkPolicy{})
	require.True(t, apierrors.IsNotFound(err), "worker rule remains after the Ledger is removed: %v", err)
	local = loadNetworkPolicy(t, ctx, stack.Name, "allow-same-namespace")
	require.Equal(t, metav1.LabelSelector{}, local.Spec.PodSelector)
}
