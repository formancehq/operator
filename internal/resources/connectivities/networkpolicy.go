package connectivities

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	. "github.com/formancehq/operator/v3/internal/core"
)

const connectivityGatewayPolicyName = "connectivity-gateway-http"

func reconcileConnectivityGatewayPolicy(ctx Context, namespace string, owner *v1beta1.Connectivity) error {
	port, protocol := intstr.FromString("http"), corev1.ProtocolTCP
	_, _, err := CreateOrUpdate[*networkingv1.NetworkPolicy](ctx,
		types.NamespacedName{Namespace: namespace, Name: connectivityGatewayPolicyName},
		func(policy *networkingv1.NetworkPolicy) error {
			policy.Spec = networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
					"app.kubernetes.io/name":      "connectivity",
					"app.kubernetes.io/instance":  connectivityDelegatedName,
					"app.kubernetes.io/component": "core",
				}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app.kubernetes.io/name": "gateway"},
					}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
				}},
			}
			return nil
		},
		WithController[*networkingv1.NetworkPolicy](ctx.GetScheme(), owner),
	)
	return err
}
