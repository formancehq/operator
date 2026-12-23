package connectivities

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
)

func TestConnectivityAdminTLSReconcilesAndWaitsForServingSecret(t *testing.T) {
	ctx := newReconcileTestContext(t)
	owner := &v1beta1.Connectivity{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "connectivity-uid"}}

	ready, err := reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || ready {
		t.Fatalf("initial reconcile = %v, %v; want pending", ready, err)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(connectivityAdminCertificateGVK)
	key := client.ObjectKey{Namespace: "stack0", Name: connectivityAdminTLSSecret}
	if err := ctx.GetClient().Get(ctx, key, cert); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(cert); ref == nil || ref.UID != owner.UID {
		t.Fatalf("serving Certificate is not owned by the stack Connectivity: %v", ref)
	}
	dns, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	if err != nil || len(dns) != 1 || dns[0] != "connectivity-admin.stack0.svc.cluster.local" {
		t.Fatalf("unexpected serving names: %v, %v", dns, err)
	}
	markConnectivityAdminCertificateReady(t, ctx, cert)
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || ready {
		t.Fatalf("reconcile without Secret = %v, %v; want pending", ready, err)
	}
	createConnectivityAdminTLSSecret(t, ctx, "stack0")
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || !ready {
		t.Fatalf("reconcile with issued Secret = %v, %v; want ready", ready, err)
	}
}

func markConnectivityAdminCertificateReady(t *testing.T, ctx credsTestContext, cert *unstructured.Unstructured) {
	t.Helper()
	if err := unstructured.SetNestedSlice(cert.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := ctx.GetClient().Update(ctx, cert); err != nil {
		t.Fatal(err)
	}
}

func createConnectivityAdminTLSSecret(t *testing.T, ctx credsTestContext, namespace string) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: connectivityAdminTLSSecret},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: {1}, corev1.TLSPrivateKeyKey: {1}, "ca.crt": {1}},
	}
	if err := ctx.GetClient().Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
}
