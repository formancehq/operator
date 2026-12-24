package connectivities

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
)

func TestConnectivityAdminTLSReusesTheIssuedServingSecret(t *testing.T) {
	ctx := newReconcileTestContext(t)
	owner := &v1beta1.Connectivity{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "connectivity-uid"}}

	if secret, err := reconcileConnectivityAdminTLS(ctx, "stack0", owner, true); err != nil || secret != "" {
		t.Fatalf("initial reconcile = %q, %v; want pending", secret, err)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(connectivityAdminCertificateGVK)
	key := client.ObjectKey{Namespace: "stack0", Name: connectivityAdminTLSSecret}
	if err := ctx.GetClient().Get(ctx, key, cert); err != nil {
		t.Fatal(err)
	}
	markConnectivityAdminCertificateReady(t, ctx, cert)
	ca, serving := newConnectivityAdminTLSSecrets(t, "stack0")
	serving.Data[connectivityAdminCAKey] = ca.Data[corev1.TLSCertKey]
	serving.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: connectivityAdminCertificateGVK.GroupVersion().String(),
		Kind:       connectivityAdminCertificateGVK.Kind, Name: cert.GetName(),
		UID: "certificate-uid", Controller: new(true),
	}}
	for _, secret := range []*corev1.Secret{ca, serving} {
		if err := ctx.GetClient().Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	secret, err := reconcileConnectivityAdminTLS(ctx, "stack0", owner, true)
	if err != nil || secret != key.Name {
		t.Fatalf("reconcile = %q, %v; want the issued Secret %q", secret, err, key.Name)
	}
	if err := ctx.GetClient().Get(ctx, key, serving); err != nil {
		t.Fatal(err)
	}
	if controller := metav1.GetControllerOf(serving); controller == nil || controller.UID != "certificate-uid" {
		t.Fatalf("cert-manager's controller reference was changed: %#v", controller)
	}
	if len(serving.OwnerReferences) != 2 || serving.OwnerReferences[1].UID != owner.UID {
		t.Fatalf("serving Secret lacks the Stack Connectivity owner: %#v", serving.OwnerReferences)
	}
	publicCopy := client.ObjectKey{Namespace: "stack0", Name: connectivityCASecretName(serving.Data[connectivityAdminCAKey])}
	if err := ctx.GetClient().Get(ctx, publicCopy, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("single-Secret mode must not create a public copy: %v", err)
	}
}

func TestConnectivityAdminTLSReconcilesAndWaitsForServingSecret(t *testing.T) {
	ctx := newReconcileTestContext(t)
	owner := &v1beta1.Connectivity{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "connectivity-uid"}}

	projection, err := reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != "" {
		t.Fatalf("initial reconcile = %v, %v; want pending", projection, err)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(connectivityAdminCertificateGVK)
	servingCertificateKey := client.ObjectKey{Namespace: "stack0", Name: connectivityAdminTLSSecret}
	if err := ctx.GetClient().Get(ctx, servingCertificateKey, cert); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(cert); ref == nil || ref.UID != owner.UID {
		t.Fatalf("serving Certificate is not owned by the stack Connectivity: %v", ref)
	}
	dns, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	if err != nil || len(dns) != 1 || dns[0] != "connectivity-admin.stack0.svc.cluster.local" {
		t.Fatalf("unexpected serving names: %v, %v", dns, err)
	}
	if err := unstructured.SetNestedField(cert.Object, "PKCS1", "spec", "privateKey", "encoding"); err != nil {
		t.Fatal(err)
	}
	if err := ctx.GetClient().Update(ctx, cert); err != nil {
		t.Fatal(err)
	}
	markConnectivityAdminCertificateReady(t, ctx, cert)
	certResourceVersion := cert.GetResourceVersion()
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != "" {
		t.Fatalf("reconcile without Secret = %v, %v; want pending", projection, err)
	}
	caSecret, servingSecret := newConnectivityAdminTLSSecrets(t, "stack0")
	if err := ctx.GetClient().Create(ctx, servingSecret); err != nil {
		t.Fatal(err)
	}
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != "" {
		t.Fatalf("reconcile without issuer Secret = %v, %v; want pending", projection, err)
	}
	key := client.ObjectKey{Namespace: "stack0", Name: connectivityCASecretName(caSecret.Data[corev1.TLSCertKey])}
	if err := ctx.GetClient().Get(ctx, key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get public CA Secret without issuer Secret = %v, want NotFound", err)
	}
	if err := ctx.GetClient().Create(ctx, caSecret); err != nil {
		t.Fatal(err)
	}
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != key.Name {
		t.Fatalf("reconcile with issued Secret = %q, %v; want %q", projection, err, key.Name)
	}
	if err := ctx.GetClient().Get(ctx, servingCertificateKey, cert); err != nil {
		t.Fatal(err)
	}
	if cert.GetResourceVersion() != certResourceVersion {
		t.Fatalf("reconciling cert-manager defaults rewrote the serving Certificate: %v", cert.GetResourceVersion())
	}
	caProjection := &corev1.Secret{}
	if err := ctx.GetClient().Get(ctx, key, caProjection); err != nil {
		t.Fatal(err)
	}
	if ref := metav1.GetControllerOf(caProjection); !controllerRefMatches(ref, v1beta1.GroupVersion.WithKind("Connectivity"), owner) {
		t.Fatalf("CA Secret has wrong controller owner: %v", ref)
	}
	assertConnectivityCASecret(t, caProjection, caSecret)
	oldCA := caSecret.DeepCopy()
	firstRV := caProjection.ResourceVersion

	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != key.Name {
		t.Fatalf("reconcile without a CA change = %q, %v; want %q", projection, err, key.Name)
	}
	if err := ctx.GetClient().Get(ctx, key, caProjection); err != nil {
		t.Fatal(err)
	}
	if caProjection.ResourceVersion != firstRV {
		t.Fatalf("projection RV changed to %q without a CA change", caProjection.ResourceVersion)
	}

	newCA, newServing := newConnectivityAdminTLSSecrets(t, "stack0")
	caSecret.Data[corev1.TLSCertKey] = newCA.Data[corev1.TLSCertKey]
	if err := ctx.GetClient().Update(ctx, caSecret); err != nil {
		t.Fatal(err)
	}
	newKey := client.ObjectKey{Namespace: "stack0", Name: connectivityCASecretName(caSecret.Data[corev1.TLSCertKey])}
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != "" {
		t.Fatalf("reconcile with leaf from previous CA = %q, %v; want pending", projection, err)
	}
	if err := ctx.GetClient().Get(ctx, newKey, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get public CA Secret before leaf reissuance = %v, want NotFound", err)
	}
	servingSecret.Data[corev1.TLSCertKey] = newServing.Data[corev1.TLSCertKey]
	if err := ctx.GetClient().Update(ctx, servingSecret); err != nil {
		t.Fatal(err)
	}
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err != nil || projection != newKey.Name || projection == key.Name {
		t.Fatalf("reconcile after leaf reissuance = %q, %v; want new projection %q", projection, err, newKey.Name)
	}
	if err := ctx.GetClient().Get(ctx, key, caProjection); err != nil {
		t.Fatal(err)
	}
	assertConnectivityCASecret(t, caProjection, oldCA)
	currentProjection := &corev1.Secret{}
	if err := ctx.GetClient().Get(ctx, newKey, currentProjection); err != nil {
		t.Fatal(err)
	}
	assertConnectivityCASecret(t, currentProjection, newCA)

	currentProjection.OwnerReferences = nil
	if err := ctx.GetClient().Update(ctx, currentProjection); err != nil {
		t.Fatal(err)
	}
	projection, err = reconcileConnectivityAdminTLS(ctx, "stack0", owner, false)
	if err == nil || projection != "" {
		t.Fatalf("reconcile with unowned CA Secret = %q, %v; want rejection", projection, err)
	}
	if err := ctx.GetClient().Get(ctx, newKey, currentProjection); err != nil {
		t.Fatal(err)
	}
	if metav1.GetControllerOf(currentProjection) != nil {
		t.Fatal("unowned CA Secret was adopted")
	}
}

func assertConnectivityCASecret(t *testing.T, projection, ca *corev1.Secret) {
	t.Helper()
	if projection.Type != corev1.SecretTypeOpaque || projection.Immutable == nil || !*projection.Immutable ||
		len(projection.Data) != 1 || !bytes.Equal(projection.Data[connectivityAdminCAKey], ca.Data[corev1.TLSCertKey]) {
		t.Fatal("projection must contain only the immutable public CA certificate")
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
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caSecret := newConnectivityTestTLSSecret(t, namespace, connectivityAdminCA, caDER, caKey)
	return caSecret, newConnectivityTestLeaf(t, caSecret, connectivityAdminTLSSecret, connectivityDelegatedName+"-admin."+namespace+".svc.cluster.local")
}

func newConnectivityTestLeaf(t *testing.T, caSecret *corev1.Secret, name string, dnsNames ...string) *corev1.Secret {
	t.Helper()
	caCertBlock, _ := pem.Decode(caSecret.Data[corev1.TLSCertKey])
	ca, err := x509.ParseCertificate(caCertBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKeyBlock, _ := pem.Decode(caSecret.Data[corev1.TLSPrivateKeyKey])
	caKey, err := x509.ParseECPrivateKey(caKeyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	servingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serving := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    ca.NotBefore,
		NotAfter:     ca.NotAfter,
		DNSNames:     dnsNames,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	servingDER, err := x509.CreateCertificate(rand.Reader, serving, ca, &servingKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return newConnectivityTestTLSSecret(t, caSecret.Namespace, name, servingDER, servingKey)
}

func newConnectivityTestTLSSecret(t *testing.T, namespace, name string, certificateDER []byte, key *ecdsa.PrivateKey) *corev1.Secret {
	t.Helper()
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}
