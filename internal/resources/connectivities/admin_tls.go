package connectivities

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
)

const (
	connectivityAdminTLSSecret        = "connectivity-admin-tls"
	connectivityAdminCA               = "connectivity-admin-ca"
	connectivityTLSIssuer             = "connectivity-admin"
	connectivityAdminCAKey            = "ca.crt"
	connectivityTLSCARefField         = "caSecretRef"
	connectivityTLSServingSecretField = "secretName"
	connectivityCASecretPrefix        = "connectivity-ca-"
)

var (
	connectivityAdminIssuerGVK      = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	connectivityAdminCertificateGVK = connectivityAdminIssuerGVK.GroupVersion().WithKind("Certificate")
)

func reconcileConnectivityAdminTLS(ctx core.Context, namespace string, owner *v1beta1.Connectivity, useServingSecret bool, additionalDNSNames ...string) (string, error) {
	const bootstrap = "connectivity-admin-selfsigned"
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
		{connectivityAdminIssuerGVK, connectivityTLSIssuer, map[string]any{"ca": map[string]any{"secretName": connectivityAdminCA}}},
		{connectivityAdminCertificateGVK, connectivityAdminTLSSecret, connectivityServingCertificateSpec(dnsName, connectivityAdminTLSSecret, additionalDNSNames...)},
	}

	servingReady := false
	for _, resource := range resources {
		ready, err := reconcileConnectivityTLSResource(ctx, namespace, owner, resource.gvk, resource.name, resource.spec)
		if meta.IsNoMatchError(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if resource.name == connectivityAdminTLSSecret {
			servingReady = ready
		}
	}
	if !servingReady {
		return "", nil
	}
	servingSecret, err := readConnectivityTLSSecret(ctx, namespace, connectivityAdminTLSSecret)
	if err != nil || servingSecret == nil {
		return "", err
	}
	if len(servingSecret.Data[corev1.TLSPrivateKeyKey]) == 0 {
		return "", nil
	}
	caSecret, err := readConnectivityTLSSecret(ctx, namespace, connectivityAdminCA)
	if err != nil || caSecret == nil {
		return "", err
	}
	publicCA := verifiedConnectivityServingCA(caSecret.Data[corev1.TLSCertKey], servingSecret.Data[corev1.TLSCertKey], dnsName)
	if len(publicCA) == 0 {
		return "", nil
	}

	if useServingSecret {
		if !bytes.Equal(publicCA, verifiedConnectivityServingCA(servingSecret.Data[connectivityAdminCAKey], servingSecret.Data[corev1.TLSCertKey], dnsName)) {
			return "", nil
		}
		if err := setConnectivityServingSecretOwner(ctx, owner, servingSecret); err != nil {
			return "", err
		}
		return servingSecret.Name, nil
	}

	return reconcileConnectivityCASecret(ctx, namespace, owner, connectivityCASecretName(publicCA), publicCA, nil)
}

func setConnectivityServingSecretOwner(ctx core.Context, owner *v1beta1.Connectivity, secret *corev1.Secret) error {
	before := secret.DeepCopy()
	// Retain cert-manager's controller reference when it owns the issued Secret.
	if err := controllerutil.SetOwnerReference(owner, secret, ctx.GetScheme()); err != nil {
		return err
	}
	if apiequality.Semantic.DeepEqual(before.OwnerReferences, secret.OwnerReferences) {
		return nil
	}
	return ctx.GetClient().Patch(ctx, secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func connectivityServingCertificateSpec(dnsName, secretName string, additionalDNSNames ...string) map[string]any {
	dnsNames := []any{dnsName}
	for _, name := range additionalDNSNames {
		dnsNames = append(dnsNames, name)
	}
	return map[string]any{
		"commonName":  dnsName,
		"dnsNames":    dnsNames,
		"secretName":  secretName,
		"duration":    "2160h",
		"renewBefore": "360h",
		"privateKey":  map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
		"usages":      []any{"digital signature", "server auth"},
		"issuerRef":   map[string]any{"name": connectivityTLSIssuer, "kind": "Issuer", "group": "cert-manager.io"},
	}
}

func reconcileConnectivityTLSResource(ctx core.Context, namespace string, owner *v1beta1.Connectivity, gvk schema.GroupVersionKind, name string, desired map[string]any) (bool, error) {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gvk)
	object.SetNamespace(namespace)
	object.SetName(name)
	operation, err := controllerutil.CreateOrUpdate(ctx, ctx.GetClient(), object, func() error {
		if err := setConnectivityAdminTLSOwner(ctx, owner, object); err != nil {
			return err
		}
		spec, _, err := unstructured.NestedMap(object.Object, "spec")
		if err != nil {
			return err
		}
		if spec == nil {
			spec = make(map[string]any)
		}
		// Keep cert-manager defaults so its Certificate can converge.
		applyConnectivityTLSFields(spec, desired)
		return unstructured.SetNestedMap(object.Object, spec, "spec")
	})
	if err != nil {
		return false, fmt.Errorf("reconcile Connectivity TLS %s %s: %w", gvk.Kind, name, err)
	}
	if gvk != connectivityAdminCertificateGVK || operation != controllerutil.OperationResultNone {
		return false, nil
	}
	conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
	if err != nil {
		return false, err
	}
	for _, entry := range conditions {
		condition, ok := entry.(map[string]any)
		if ok && condition["type"] == "Ready" && condition["status"] == "True" {
			return true, nil
		}
	}
	return false, nil
}

func applyConnectivityTLSFields(current, desired map[string]any) {
	for name, value := range desired {
		oldMap, hasOldMap := current[name].(map[string]any)
		newMap, hasNewMap := value.(map[string]any)
		if hasOldMap && hasNewMap {
			applyConnectivityTLSFields(oldMap, newMap)
			continue
		}
		current[name] = value
	}
}

func reconcileConnectivityCASecret(ctx core.Context, namespace string, owner *v1beta1.Connectivity, name string, publicCA []byte, labels map[string]string) (string, error) {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	var secret corev1.Secret
	err := ctx.GetAPIReader().Get(ctx, key, &secret)
	if apierrors.IsNotFound(err) {
		projection := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
			Type:       corev1.SecretTypeOpaque,
			Immutable:  ptr.To(true),
			Data:       map[string][]byte{connectivityAdminCAKey: publicCA},
		}
		if err := setConnectivityAdminTLSOwner(ctx, owner, projection); err != nil {
			return "", err
		}
		err = ctx.GetClient().Create(ctx, projection)
		if err == nil {
			return name, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create Connectivity CA Secret %s: %w", key, err)
		}
		err = ctx.GetAPIReader().Get(ctx, key, &secret)
	}
	if err != nil {
		return "", fmt.Errorf("read Connectivity CA Secret %s: %w", key, err)
	}
	if !controllerRefMatches(metav1.GetControllerOf(&secret), v1beta1.GroupVersion.WithKind("Connectivity"), owner) {
		return "", fmt.Errorf("Connectivity CA Secret %s is not controlled by the stack Connectivity", key)
	}
	if !secret.DeletionTimestamp.IsZero() || secret.Type != corev1.SecretTypeOpaque || !ptr.Deref(secret.Immutable, false) ||
		len(secret.Data) != 1 || !bytes.Equal(secret.Data[connectivityAdminCAKey], publicCA) {
		return "", fmt.Errorf("Connectivity CA Secret %s does not contain the expected immutable CA", key)
	}
	for label, value := range labels {
		if secret.Labels[label] != value {
			return "", fmt.Errorf("Connectivity CA Secret %s does not have the expected label %s", key, label)
		}
	}
	return name, nil
}

func connectivityCASecretName(publicCA []byte) string {
	return connectivityCASecretPrefix + connectivityCAFingerprint(publicCA)
}

func connectivityCAFingerprint(publicCA []byte) string {
	digest := sha256.Sum256(publicCA)
	return fmt.Sprintf("%x", digest[:20])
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

func readConnectivityTLSSecret(ctx core.Context, namespace, name string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Connectivity TLS Secret %s: %w", name, err)
	}
	if secret.Type != corev1.SecretTypeTLS || !secret.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return &secret, nil
}

func verifiedConnectivityServingCA(caPEM, servingPEM []byte, dnsName string, additionalDNSNames ...string) []byte {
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
	for _, name := range additionalDNSNames {
		if err := serving.VerifyHostname(name); err != nil {
			return nil
		}
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
}

type connectivityTLSFields struct {
	adminSecret, caRef bool
}

func connectivityTLSFieldsSupported(ctx core.Context) (connectivityTLSFields, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Name: "connectivities." + connectivityGVK.Group}, crd)
	if apierrors.IsNotFound(err) {
		return connectivityTLSFields{}, nil
	}
	if err != nil {
		return connectivityTLSFields{}, fmt.Errorf("read delegated Connectivity CRD: %w", err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Name == connectivityGVK.Version && version.Served && version.Schema != nil && version.Schema.OpenAPIV3Schema != nil {
			spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
			tls := spec.Properties["tls"]
			ref := tls.Properties[connectivityTLSCARefField]
			return connectivityTLSFields{
				adminSecret: tls.Properties[connectivityTLSServingSecretField].Type == "string",
				caRef:       ref.Properties["name"].Type == "string" && ref.Properties["key"].Type == "string",
			}, nil
		}
	}
	return connectivityTLSFields{}, nil
}
