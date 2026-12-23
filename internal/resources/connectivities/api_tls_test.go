package connectivities

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

func testConnectivityGatewayTLSUpgrade(t *testing.T, ctx credsTestContext, stack *v1beta1.Stack, connectivity *v1beta1.Connectivity, deployment *appsv1.Deployment, crd *apiextensionsv1.CustomResourceDefinition) {
	t.Helper()

	reconcilePending := func() {
		t.Helper()
		err := Reconcile(ctx, stack, connectivity, "v1.0.0")
		require.True(t, core.IsApplicationError(err), "wanted pending, got %v", err)
		require.False(t, gatewayHTTPAPIExists(t, ctx, stack.Name))
	}

	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKeyFromObject(crd), crd))
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["api"] = apiextensionsv1.JSONSchemaProps{
		Properties: map[string]apiextensionsv1.JSONSchemaProps{"tls": {
			Properties: map[string]apiextensionsv1.JSONSchemaProps{"secretName": {Type: "string"}},
		}},
	}
	require.NoError(t, ctx.GetClient().Update(ctx, crd))
	reconcilePending()

	serverName := "connectivity-api." + stack.Name + ".svc.cluster.local"
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(connectivityAdminCertificateGVK)
	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKey{Namespace: stack.Name, Name: connectivityAPITLSSecret}, cert))
	dnsNames, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	require.NoError(t, err)
	require.Equal(t, []string{serverName}, dnsNames)
	issuer, _, err := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	require.NoError(t, err)
	require.Equal(t, connectivityTLSIssuer, issuer)
	markConnectivityAdminCertificateReady(t, ctx, cert)

	ca := &corev1.Secret{}
	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKey{Namespace: stack.Name, Name: connectivityAdminCA}, ca))
	badLeaf := newConnectivityTestLeaf(t, ca, connectivityAPITLSSecret, "connectivity-admin."+stack.Name+".svc.cluster.local")
	require.NoError(t, ctx.GetClient().Create(ctx, badLeaf))
	reconcilePending()
	require.Equal(t, "APITLSPending", connectivity.Status.Conditions[0].Reason)

	leaf := newConnectivityTestLeaf(t, ca, connectivityAPITLSSecret, serverName)
	badLeaf.Data = leaf.Data
	require.NoError(t, ctx.GetClient().Update(ctx, badLeaf))
	reconcilePending()

	delegated := newDelegatedConnectivity(stack.Name)
	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKeyFromObject(delegated), delegated))
	secretName, _, err := unstructured.NestedString(delegated.Object, "spec", "api", "tls", "secretName")
	require.NoError(t, err)
	require.Equal(t, connectivityAPITLSSecret, secretName)
	reconcilePending() // The caller can still reach only the previous HTTP listener.

	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKeyFromObject(deployment), deployment))
	deployment.Generation++
	container := &deployment.Spec.Template.Spec.Containers[0]
	container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{Scheme: corev1.URISchemeHTTPS, Port: intstr.FromString("http"), Path: "/_healthcheck"},
	}}
	container.Args = append(container.Args, "--api-tls-cert-file="+connectivityAPITLSPath+"/tls.crt", "--api-tls-key-file="+connectivityAPITLSPath+"/tls.key")
	container.VolumeMounts = []corev1.VolumeMount{{Name: connectivityAPITLSVolume, MountPath: connectivityAPITLSPath, ReadOnly: true}}
	deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name: connectivityAPITLSVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: connectivityAPITLSSecret,
		}},
	}}
	require.NoError(t, ctx.GetClient().Update(ctx, deployment))
	reconcilePending() // Kubernetes has yet to confirm the new rollout.

	deployment.Status.ObservedGeneration = deployment.Generation
	require.NoError(t, ctx.GetClient().Status().Update(ctx, deployment))
	require.NoError(t, Reconcile(ctx, stack, connectivity, "v1.0.0"))

	route := &v1beta1.GatewayHTTPAPI{}
	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKey{Name: stack.Name + "-connectivity"}, route))
	require.Len(t, route.Spec.Rules, 1)
	backend := route.Spec.Rules[0].BackendRef
	require.NotNil(t, backend)
	require.Equal(t, "connectivity-api", backend.Name)
	require.EqualValues(t, 8080, backend.Port)
	require.NotNil(t, backend.TLS)
	require.Equal(t, "ca.crt", backend.TLS.CASecretKey)
	require.Equal(t, serverName, backend.TLS.ServerName)

	projected := &corev1.Secret{}
	require.NoError(t, ctx.GetClient().Get(ctx, client.ObjectKey{Namespace: stack.Name, Name: backend.TLS.SecretName}, projected))
	require.Equal(t, "true", projected.Labels[v1beta1.GatewayBackendTLSSecretLabel])
	require.Equal(t, new(true), projected.Immutable)
	require.Equal(t, map[string][]byte{"ca.crt": ca.Data[corev1.TLSCertKey]}, projected.Data)
	require.Equal(t, connectivity.UID, metav1.GetControllerOf(projected).UID)

	require.NoError(t, Reconcile(ctx, stack, connectivity, "v1.0.0"))
	require.True(t, gatewayHTTPAPIExists(t, ctx, stack.Name))
}
