package connectivities

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	caSecret, servingSecret := newConnectivityAdminTLSSecrets(t, "stack0")
	if err := ctx.GetClient().Create(ctx, servingSecret); err != nil {
		t.Fatal(err)
	}
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || ready {
		t.Fatalf("reconcile without issuer Secret = %v, %v; want pending", ready, err)
	}
	configMapKey := client.ObjectKey{Namespace: "stack0", Name: connectivityAdminCA}
	if err := ctx.GetClient().Get(ctx, configMapKey, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get ConfigMap without issuer Secret = %v, want NotFound", err)
	}
	if err := ctx.GetClient().Create(ctx, caSecret); err != nil {
		t.Fatal(err)
	}
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || !ready {
		t.Fatalf("reconcile with issued Secret = %v, %v; want ready", ready, err)
	}
	configMap := &corev1.ConfigMap{}
	if err := ctx.GetClient().Get(ctx, configMapKey, configMap); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(configMap); !controllerRefMatches(ref, v1beta1.GroupVersion.WithKind("Connectivity"), owner) {
		t.Fatalf("CA ConfigMap has wrong controller owner: %v", ref)
	}
	assertConnectivityAdminCA(t, configMap, caSecret)

	newCA, newServing := newConnectivityAdminTLSSecrets(t, "stack0")
	caSecret.Data[corev1.TLSCertKey] = newCA.Data[corev1.TLSCertKey]
	if err := ctx.GetClient().Update(ctx, caSecret); err != nil {
		t.Fatal(err)
	}
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || ready {
		t.Fatalf("reconcile with leaf from previous CA = %v, %v; want pending", ready, err)
	}
	previousCA := configMap.Data[connectivityAdminCAKey]
	if err := ctx.GetClient().Get(ctx, configMapKey, configMap); err != nil {
		t.Fatal(err)
	}
	if configMap.Data[connectivityAdminCAKey] != previousCA {
		t.Fatal("projection changed before leaf was reissued")
	}
	servingSecret.Data[corev1.TLSCertKey] = newServing.Data[corev1.TLSCertKey]
	if err := ctx.GetClient().Update(ctx, servingSecret); err != nil {
		t.Fatal(err)
	}
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err != nil || !ready {
		t.Fatalf("reconcile after leaf reissuance = %v, %v; want ready", ready, err)
	}
	if err := ctx.GetClient().Get(ctx, configMapKey, configMap); err != nil {
		t.Fatal(err)
	}
	assertConnectivityAdminCA(t, configMap, newCA)

	configMap.OwnerReferences = nil
	if err := ctx.GetClient().Update(ctx, configMap); err != nil {
		t.Fatal(err)
	}
	ready, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner)
	if err == nil || ready {
		t.Fatalf("reconcile with unowned ConfigMap = %v, %v; want rejection", ready, err)
	}
	if err := ctx.GetClient().Get(ctx, configMapKey, configMap); err != nil {
		t.Fatal(err)
	}
	if metav1.GetControllerOf(configMap) != nil {
		t.Fatal("unowned CA ConfigMap was adopted")
	}
}

func assertConnectivityAdminCA(t *testing.T, configMap *corev1.ConfigMap, ca *corev1.Secret) {
	t.Helper()
	if !reflect.DeepEqual(configMap.Data, map[string]string{connectivityAdminCAKey: string(ca.Data[corev1.TLSCertKey])}) || len(configMap.BinaryData) != 0 {
		t.Fatal("projection differs from the public CA certificate")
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
	ca, serving := newConnectivityAdminTLSSecrets(t, namespace)
	for _, secret := range []*corev1.Secret{ca, serving} {
		if err := ctx.GetClient().Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
}

func newConnectivityAdminTLSSecrets(t *testing.T, namespace string) (*corev1.Secret, *corev1.Secret) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	servingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	validFrom := time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC)
	validUntil := time.Date(2120, time.January, 1, 0, 0, 0, 0, time.UTC)
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: connectivityAdminCA + "." + namespace},
		NotBefore:             validFrom,
		NotAfter:              validUntil,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	serving := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    validFrom,
		NotAfter:     validUntil,
		DNSNames:     []string{connectivityDelegatedName + "-admin." + namespace + ".svc.cluster.local"},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	servingDER, err := x509.CreateCertificate(rand.Reader, serving, ca, &servingKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	newSecret := func(name string, certificateDER []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Type:       corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER}),
				corev1.TLSPrivateKeyKey: {1},
			},
		}
	}
	return newSecret(connectivityAdminCA, caDER), newSecret(connectivityAdminTLSSecret, servingDER)
}
