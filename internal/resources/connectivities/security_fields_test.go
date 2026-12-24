package connectivities

import (
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

func connectivityCRDWithSpec(properties map[string]apiextensionsv1.JSONSchemaProps) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "connectivities." + connectivityGVK.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
			Name: connectivityGVK.Version, Served: true,
			Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Properties: properties}},
			}},
		}}},
	}
}

func TestConnectivityIsCreatedWithInternalTLSAndAuthentication(t *testing.T) {
	previous := connectivityAvailable
	connectivityAvailable = true
	t.Cleanup(func() { connectivityAvailable = previous })

	tlsSchema := apiextensionsv1.JSONSchemaProps{Properties: map[string]apiextensionsv1.JSONSchemaProps{
		connectivityTLSServingSecretField: {Type: "string"},
	}}
	for name, test := range map[string]struct {
		schema   map[string]apiextensionsv1.JSONSchemaProps
		wantAuth bool
	}{
		"current CRD": {
			schema: map[string]apiextensionsv1.JSONSchemaProps{
				"tls":                           tlsSchema,
				connectivityAdminAuthField:      {Type: "boolean"},
				connectivityConnectorsAuthField: {Type: "boolean"},
			},
			wantAuth: true,
		},
		"CRD without the authentication switches": {
			schema: map[string]apiextensionsv1.JSONSchemaProps{"tls": tlsSchema},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ledger, credentials := newReadyLedgerPrerequisites()
			ctx := newReconcileTestContext(t, ledger, credentials, newStackGateway("stack0"), connectivityCRDWithSpec(test.schema))
			stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "stack-uid"}}
			connectivity := &v1beta1.Connectivity{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: "connectivity-uid"}}
			connectivity.Spec.Stack = stack.Name

			// The first reconciliation creates the resource. cert-manager has not
			// issued any Secret yet.
			if err := Reconcile(ctx, stack, connectivity, "v1.0.0"); !core.IsApplicationError(err) {
				t.Fatalf("Reconcile() returned %v, want pending", err)
			}
			created := newDelegatedConnectivity(stack.Name)
			key := client.ObjectKeyFromObject(created)
			if err := ctx.GetClient().Get(ctx, key, created); err != nil {
				t.Fatal(err)
			}
			secretName, _, err := unstructured.NestedString(created.Object, "spec", "tls", connectivityTLSServingSecretField)
			if err != nil || secretName != connectivityAdminTLSSecret {
				t.Fatalf("spec.tls.secretName = %q, %v; want %q before issuance", secretName, err, connectivityAdminTLSSecret)
			}
			for _, field := range []string{connectivityAdminAuthField, connectivityConnectorsAuthField} {
				enabled, found, err := unstructured.NestedBool(created.Object, "spec", field)
				if err != nil || found != test.wantAuth || enabled != test.wantAuth {
					t.Fatalf("spec.%s = %v (found=%v), %v; want %v", field, enabled, found, err, test.wantAuth)
				}
			}

			// Waiting for the certificate neither rewrites the resource nor hides
			// the cause behind the delegated readiness.
			if err := Reconcile(ctx, stack, connectivity, "v1.0.0"); !core.IsApplicationError(err) {
				t.Fatalf("Reconcile() returned %v, want pending", err)
			}
			unchanged := newDelegatedConnectivity(stack.Name)
			if err := ctx.GetClient().Get(ctx, key, unchanged); err != nil {
				t.Fatal(err)
			}
			if unchanged.GetResourceVersion() != created.GetResourceVersion() {
				t.Fatal("reconciliation without a change rewrote the delegated Connectivity")
			}
			pending := false
			for _, condition := range connectivity.Status.Conditions {
				pending = pending || condition.Reason == "AdminTLSPending"
			}
			if !pending {
				t.Fatalf("conditions = %#v, want AdminTLSPending", connectivity.Status.Conditions)
			}
		})
	}
}
