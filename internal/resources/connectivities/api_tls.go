package connectivities

import (
	"crypto/tls"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const connectivityGatewayCASecretPrefix = "connectivity-api-tls-ca-"

func connectivityAPIServerName(namespace string) string {
	return connectivityDelegatedName + "-api." + namespace + ".svc.cluster.local"
}

func reconcileConnectivityGatewayCA(ctx core.Context, namespace string, owner *v1beta1.Connectivity, secretName string, dnsNames []string) (string, error) {
	if secretName == "" {
		return "", nil
	}
	serving, err := readConnectivityTLSSecret(ctx, namespace, secretName)
	if err != nil || serving == nil {
		return "", err
	}
	cert := serving.Data[corev1.TLSCertKey]
	if _, err := tls.X509KeyPair(cert, serving.Data[corev1.TLSPrivateKeyKey]); err != nil {
		return "", nil
	}
	publicCA := verifiedConnectivityServingCA(serving.Data[connectivityAdminCAKey], cert, connectivityAPIServerName(namespace), dnsNames...)
	if len(publicCA) == 0 {
		return "", nil
	}

	// Gateway mounts every key in the backend Secret. Give it only the CA.
	name := connectivityGatewayCASecretPrefix + connectivityCAFingerprint(publicCA)[:32]
	return reconcileConnectivityCASecret(ctx, namespace, owner, name, publicCA,
		map[string]string{v1beta1.GatewayBackendTLSSecretLabel: "true"})
}

func connectivityAPIHasHTTPSProbe(deployment *appsv1.Deployment) bool {
	container := connectivityAPIContainer(deployment)
	return container != nil && container.ReadinessProbe != nil && container.ReadinessProbe.HTTPGet != nil &&
		container.ReadinessProbe.HTTPGet.Scheme == corev1.URISchemeHTTPS &&
		container.ReadinessProbe.HTTPGet.Port.StrVal == "http"
}

func connectivityGatewayUsesTLS(httpAPI *v1beta1.GatewayHTTPAPI, namespace string) bool {
	if len(httpAPI.Spec.Rules) != 1 || httpAPI.Spec.Rules[0].BackendRef == nil {
		return false
	}
	backend := httpAPI.Spec.Rules[0].BackendRef
	expected := connectivityAPIBackendRef()
	return backend.Name == expected.Name && backend.Port == expected.Port && backend.TLS != nil &&
		backend.TLS.ServerName == connectivityAPIServerName(namespace) && backend.TLS.CASecretKey == connectivityAdminCAKey &&
		strings.HasPrefix(backend.TLS.SecretName, connectivityGatewayCASecretPrefix)
}
