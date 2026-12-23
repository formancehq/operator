package connectivities

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const (
	connectivityAdminTLSSecret = "connectivity-admin-tls"
	connectivityAdminCA        = "connectivity-admin-ca"
	connectivityAdminCAKey     = "ca.crt"
	connectivityAdminCAField   = "adminTLSCARef"
)

var (
	connectivityAdminIssuerGVK      = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	connectivityAdminCertificateGVK = connectivityAdminIssuerGVK.GroupVersion().WithKind("Certificate")
)

func reconcileConnectivityAdminTLS(ctx core.Context, namespace string, owner *v1beta1.Connectivity) (bool, error) {
	const bootstrap = "connectivity-admin-selfsigned"
	const issuer = "connectivity-admin"
	dnsName := connectivityDelegatedName + "-admin." + namespace + ".svc.cluster.local"

	resources := []struct {
		gvk  schema.GroupVersionKind
		name string
		spec map[string]any
	}{
		{connectivityAdminIssuerGVK, bootstrap, map[string]any{"selfSigned": map[string]any{}}},
		{connectivityAdminCertificateGVK, connectivityAdminCA, map[string]any{
			"isCA":        true,
			"commonName":  connectivityAdminCA + "." + namespace,
			"secretName":  connectivityAdminCA,
			"duration":    "87600h",
			"renewBefore": "720h",
			"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Never"},
			"usages":      []any{"cert sign", "crl sign"},
			"issuerRef":   map[string]any{"name": bootstrap, "kind": "Issuer", "group": "cert-manager.io"},
		}},
		{connectivityAdminIssuerGVK, issuer, map[string]any{"ca": map[string]any{"secretName": connectivityAdminCA}}},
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
			if err := setConnectivityAdminTLSOwner(ctx, owner, object); err != nil {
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
	servingSecret, err := readConnectivityAdminTLSSecret(ctx, namespace, connectivityAdminTLSSecret)
	if err != nil || servingSecret == nil {
		return false, err
	}
	if len(servingSecret.Data[corev1.TLSPrivateKeyKey]) == 0 {
		return false, nil
	}
	caSecret, err := readConnectivityAdminTLSSecret(ctx, namespace, connectivityAdminCA)
	if err != nil || caSecret == nil {
		return false, err
	}
	publicCA := verifiedConnectivityAdminCA(caSecret.Data[corev1.TLSCertKey], servingSecret.Data[corev1.TLSCertKey], dnsName)
	if len(publicCA) == 0 {
		return false, nil
	}

	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: connectivityAdminCA}}
	_, err = controllerutil.CreateOrUpdate(ctx, ctx.GetClient(), configMap, func() error {
		if err := setConnectivityAdminTLSOwner(ctx, owner, configMap); err != nil {
			return err
		}
		configMap.Data = map[string]string{connectivityAdminCAKey: string(publicCA)}
		configMap.BinaryData = nil
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("reconcile Connectivity Admin CA ConfigMap: %w", err)
	}
	return true, nil
}

func setConnectivityAdminTLSOwner(ctx core.Context, owner *v1beta1.Connectivity, object client.Object) error {
	if object.GetResourceVersion() != "" &&
		!controllerRefMatches(metav1.GetControllerOf(object), v1beta1.GroupVersion.WithKind("Connectivity"), owner) {
		return fmt.Errorf("%s is not controlled by the stack Connectivity", client.ObjectKeyFromObject(object))
	}
	if !object.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("%s is being deleted", client.ObjectKeyFromObject(object))
	}
	return controllerutil.SetControllerReference(owner, object, ctx.GetScheme())
}

func readConnectivityAdminTLSSecret(ctx core.Context, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Connectivity Admin TLS Secret %s: %w", name, err)
	}
	if secret.Type != corev1.SecretTypeTLS || !secret.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return &secret, nil
}

func verifiedConnectivityAdminCA(caPEM, servingPEM []byte, dnsName string) []byte {
	caBlock, rest := pem.Decode(caPEM)
	if caBlock == nil || caBlock.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		return nil
	}
	servingBlock, _ := pem.Decode(servingPEM)
	if servingBlock == nil || servingBlock.Type != "CERTIFICATE" {
		return nil
	}
	serving, err := x509.ParseCertificate(servingBlock.Bytes)
	if err != nil || serving.IsCA {
		return nil
	}
	// The issuer uses a stable CA key. Verifying with the active CA also
	// covers renewal of that CA before cert-manager renews the serving leaf.
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := serving.Verify(x509.VerifyOptions{DNSName: dnsName, Roots: roots}); err != nil {
		return nil
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
}

func connectivityAdminCARefSupported(ctx core.Context) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Name: "connectivities." + connectivityGVK.Group}, crd)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read delegated Connectivity CRD: %w", err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Name == connectivityGVK.Version && version.Served && version.Schema != nil && version.Schema.OpenAPIV3Schema != nil {
			spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
			_, supported := spec.Properties[connectivityAdminCAField]
			return supported, nil
		}
	}
	return false, nil
}
