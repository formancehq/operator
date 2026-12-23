package connectivities

import (
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
)

func TestConnectivityGatewayPolicyAdmitsOnlySameNamespaceGatewayHTTP(t *testing.T) {
	ctx := newReconcileTestContext(t)
	owner := &v1beta1.Connectivity{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "connectivity-uid"}}

	for i := 0; i < 2; i++ {
		if err := reconcileConnectivityGatewayPolicy(ctx, "stack0", owner); err != nil {
			t.Fatal(err)
		}
	}
	var policy networkingv1.NetworkPolicy
	if err := ctx.GetClient().Get(ctx, client.ObjectKey{Namespace: "stack0", Name: connectivityGatewayPolicyName}, &policy); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(&policy); ref == nil || ref.UID != owner.UID {
		t.Fatalf("policy owner = %v", ref)
	}
	if labels := policy.Spec.PodSelector.MatchLabels; len(labels) != 3 ||
		labels["app.kubernetes.io/name"] != "connectivity" || labels["app.kubernetes.io/instance"] != connectivityDelegatedName ||
		labels["app.kubernetes.io/component"] != "core" {
		t.Fatalf("unexpected destination selector: %v", labels)
	}
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 1 || len(policy.Spec.Ingress[0].Ports) != 1 {
		t.Fatalf("unexpected ingress: %+v", policy.Spec.Ingress)
	}
	source := policy.Spec.Ingress[0].From[0]
	if source.NamespaceSelector != nil || source.IPBlock != nil || source.PodSelector == nil ||
		source.PodSelector.MatchLabels["app.kubernetes.io/name"] != "gateway" {
		t.Fatalf("unexpected ingress source: %+v", source)
	}
	port := policy.Spec.Ingress[0].Ports[0].Port
	if port == nil || port.String() != "http" {
		t.Fatalf("unexpected destination port: %v", port)
	}
}
