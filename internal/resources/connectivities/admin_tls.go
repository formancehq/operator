package connectivities

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const connectivityAdminTLSSecret = "connectivity-admin-tls"

var (
	connectivityAdminIssuerGVK      = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	connectivityAdminCertificateGVK = connectivityAdminIssuerGVK.GroupVersion().WithKind("Certificate")
)

func reconcileConnectivityAdminTLS(ctx core.Context, namespace string, owner *v1beta1.Connectivity) (bool, error) {
	const ca = "connectivity-admin-ca"
	const bootstrap = "connectivity-admin-selfsigned"
	const issuer = "connectivity-admin"
	dnsName := connectivityDelegatedName + "-admin." + namespace + ".svc.cluster.local"

	resources := []struct {
		gvk  schema.GroupVersionKind
		name string
		spec map[string]any
	}{
		{connectivityAdminIssuerGVK, bootstrap, map[string]any{"selfSigned": map[string]any{}}},
		{connectivityAdminCertificateGVK, ca, map[string]any{
			"isCA":        true,
			"commonName":  "connectivity-admin-ca." + namespace,
			"secretName":  ca,
			"duration":    "87600h",
			"renewBefore": "720h",
			"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Never"},
			"usages":      []any{"cert sign", "crl sign"},
			"issuerRef":   map[string]any{"name": bootstrap, "kind": "Issuer", "group": "cert-manager.io"},
		}},
		{connectivityAdminIssuerGVK, issuer, map[string]any{"ca": map[string]any{"secretName": ca}}},
		{connectivityAdminCertificateGVK, connectivityAdminTLSSecret, map[string]any{
			"commonName":  dnsName,
			"dnsNames":    []any{dnsName},
			"secretName":  connectivityAdminTLSSecret,
			"duration":    "2160h",
			"renewBefore": "360h",
			"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
			"usages":      []any{"digital signature", "server auth"},
			"issuerRef":   map[string]any{"name": issuer, "kind": "Issuer", "group": "cert-manager.io"},
		}},
	}

	servingReady := false
	for _, resource := range resources {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(resource.gvk)
		object.SetNamespace(namespace)
		object.SetName(resource.name)
		operation, err := controllerutil.CreateOrUpdate(ctx, ctx.GetClient(), object, func() error {
			if err := controllerutil.SetControllerReference(owner, object, ctx.GetScheme()); err != nil {
				return err
			}
			return unstructured.SetNestedMap(object.Object, resource.spec, "spec")
		})
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reconcile Admin TLS %s %s: %w", resource.gvk.Kind, resource.name, err)
		}
		if resource.name == connectivityAdminTLSSecret && operation == controllerutil.OperationResultNone {
			conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
			if err != nil {
				return false, err
			}
			for _, entry := range conditions {
				condition, ok := entry.(map[string]any)
				if ok && condition["type"] == "Ready" && condition["status"] == "True" {
					servingReady = true
				}
			}
		}
	}
	if !servingReady {
		return false, nil
	}
	var secret corev1.Secret
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: connectivityAdminTLSSecret}, &secret)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return secret.Type == corev1.SecretTypeTLS && secret.DeletionTimestamp.IsZero() &&
		len(secret.Data[corev1.TLSCertKey]) > 0 && len(secret.Data[corev1.TLSPrivateKeyKey]) > 0 && len(secret.Data["ca.crt"]) > 0, nil
}
