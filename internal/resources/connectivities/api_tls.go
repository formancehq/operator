package connectivities

import (
	"crypto/tls"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const (
	connectivityAPITLSSecret          = "connectivity-api-tls-serving"
	connectivityGatewayCASecretPrefix = "connectivity-api-tls-ca-"
	connectivityAPITLSVolume          = "registration-api-tls"
	connectivityAPITLSPath            = "/etc/connectivity/api-tls"
)

func connectivityAPIServerName(namespace string) string {
	return connectivityDelegatedName + "-api." + namespace + ".svc.cluster.local"
}

func reconcileConnectivityAPITLS(ctx core.Context, namespace string, owner *v1beta1.Connectivity) (string, error) {
	dnsName := connectivityAPIServerName(namespace)
	ready, err := reconcileConnectivityTLSResource(ctx, namespace, owner, connectivityAdminCertificateGVK,
		connectivityAPITLSSecret, connectivityServingCertificateSpec(dnsName, connectivityAPITLSSecret))
	if meta.IsNoMatchError(err) {
		return "", nil
	}
	if err != nil || !ready {
		return "", err
	}
	serving, err := readConnectivityTLSSecret(ctx, namespace, connectivityAPITLSSecret)
	if err != nil || serving == nil {
		return "", err
	}
	cert := serving.Data[corev1.TLSCertKey]
	if _, err := tls.X509KeyPair(cert, serving.Data[corev1.TLSPrivateKeyKey]); err != nil {
		return "", nil
	}
	ca, err := readConnectivityTLSSecret(ctx, namespace, connectivityAdminCA)
	if err != nil || ca == nil {
		return "", err
	}
	publicCA := verifiedConnectivityServingCA(ca.Data[corev1.TLSCertKey], cert, dnsName)
	if len(publicCA) == 0 {
		return "", nil
	}

	if err := setConnectivityServingSecretOwner(ctx, owner, serving); err != nil {
		return "", err
	}

	// Gateway mounts every key in the backend Secret. Give it only the CA.
	name := connectivityGatewayCASecretPrefix + connectivityCAFingerprint(publicCA)[:32]
	return reconcileConnectivityCASecret(ctx, namespace, owner, name, publicCA,
		map[string]string{v1beta1.GatewayBackendTLSSecretLabel: "true"})
}

func connectivityAPIHasHTTPSProbe(deployment *appsv1.Deployment) bool {
	container := connectivityAPIContainer(deployment)
	return container != nil && container.ReadinessProbe != nil && container.ReadinessProbe.HTTPGet != nil &&
		container.ReadinessProbe.HTTPGet.Scheme == corev1.URISchemeHTTPS
}

func connectivityAPIUsesTLS(deployment *appsv1.Deployment) bool {
	if !connectivityAPIHasHTTPSProbe(deployment) {
		return false
	}
	container := connectivityAPIContainer(deployment)
	if container.ReadinessProbe.HTTPGet.Port.StrVal != "http" ||
		!slices.Contains(container.Args, "--api-tls-cert-file="+connectivityAPITLSPath+"/tls.crt") ||
		!slices.Contains(container.Args, "--api-tls-key-file="+connectivityAPITLSPath+"/tls.key") {
		return false
	}
	mounted := slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.Name == connectivityAPITLSVolume && mount.MountPath == connectivityAPITLSPath && mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == ""
	})
	return mounted && slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == connectivityAPITLSVolume && volume.Secret != nil && volume.Secret.SecretName == connectivityAPITLSSecret
	})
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
