package ledgers

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

type ledgerTLSReadContext struct {
	core.Context
	reader client.Reader
}

func (c ledgerTLSReadContext) GetAPIReader() client.Reader { return c.reader }

func TestLedgerV3TLSReadsIssuedSecretBeforeCacheCatchesUp(t *testing.T) {
	previous := ledgerV3CertManagerAvailable
	ledgerV3CertManagerAvailable = true
	t.Cleanup(func() { ledgerV3CertManagerAvailable = previous })

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1beta1.AddToScheme(scheme))
	for _, gvk := range []schema.GroupVersionKind{ledgerV3IssuerGVK, ledgerV3CertificateGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
	}
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack"}}
	ledger := &v1beta1.Ledger{ObjectMeta: metav1.ObjectMeta{Name: "ledger", UID: "ledger-uid"}}
	certificate := newLedgerV3Resource(ledgerV3CertificateGVK)
	certificate.SetName(ledgerV3TLSName(stack.Name))
	certificate.SetNamespace(stack.Name)
	certificate.Object["status"] = map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
	}
	cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(certificate).Build()
	ca := []byte("fixture CA")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: certificate.GetName(), Namespace: stack.Name},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("fixture certificate"),
			corev1.TLSPrivateKeyKey: []byte("fixture key"),
			ledgerV3TLSCASecretKey:  ca,
		},
	}
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	ctx := ledgerTLSReadContext{
		Context: suspensionTestContext{Context: t.Context(), client: cached, scheme: scheme},
		reader:  live,
	}
	ready, message, hash, err := createOrUpdateV3TLSResources(ctx, stack, ledger, false)
	require.NoError(t, err)
	require.True(t, ready, message)
	require.Equal(t, ledgerV3TLSCAHash(ca), hash)
}
