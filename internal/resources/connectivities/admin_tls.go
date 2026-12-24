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
	connectivityAdminCAKey            = "ca.crt"
	connectivityTLSCARefField         = "caSecretRef"
	connectivityTLSServingSecretField = "secretName"
	connectivityAdminAuthField        = "adminAuth"
	connectivityConnectorsAuthField   = "connectorsAuth"
	connectivityCASecretPrefix        = "connectivity-ca-"
)

var (
	connectivityAdminIssuerGVK      = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	connectivityAdminCertificateGVK = connectivityAdminIssuerGVK.GroupVersion().WithKind("Certificate")
)

func reconcileConnectivityAdminTLS(ctx core.Context, namespace string, owner *v1beta1.Connectivity, useServingSecret bool) (string, error) {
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
			spec, _, err := unstructured.NestedMap(object.Object, "spec")
			if err != nil {
				return err
			}
			if spec == nil {
				spec = make(map[string]any)
			}
			// Keep cert-manager defaults so the serving Certificate can converge.
			applyConnectivityTLSFields(spec, resource.spec)
			return unstructured.SetNestedMap(object.Object, spec, "spec")
		})
		if meta.IsNoMatchError(err) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("reconcile Admin TLS %s %s: %w", resource.gvk.Kind, resource.name, err)
		}
		if resource.name == connectivityAdminTLSSecret && operation == controllerutil.OperationResultNone {
			conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
			if err != nil {
				return "", err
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
		return "", nil
	}
	servingSecret, err := readConnectivityAdminTLSSecret(ctx, namespace, connectivityAdminTLSSecret)
	if err != nil || servingSecret == nil {
		return "", err
	}
	if len(servingSecret.Data[corev1.TLSPrivateKeyKey]) == 0 {
		return "", nil
	}
	caSecret, err := readConnectivityAdminTLSSecret(ctx, namespace, connectivityAdminCA)
	if err != nil || caSecret == nil {
		return "", err
	}
	publicCA := verifiedConnectivityAdminCA(caSecret.Data[corev1.TLSCertKey], servingSecret.Data[corev1.TLSCertKey], dnsName)
	if len(publicCA) == 0 {
		return "", nil
	}

	if useServingSecret {
		if !bytes.Equal(publicCA, verifiedConnectivityAdminCA(servingSecret.Data[connectivityAdminCAKey], servingSecret.Data[corev1.TLSCertKey], dnsName)) {
			return "", nil
		}
		before := servingSecret.DeepCopy()
		// Retain cert-manager's controller reference when it owns the issued Secret.
		if err := controllerutil.SetOwnerReference(owner, servingSecret, ctx.GetScheme()); err != nil {
			return "", err
		}
		if !apiequality.Semantic.DeepEqual(before.OwnerReferences, servingSecret.OwnerReferences) {
			if err := ctx.GetClient().Patch(ctx, servingSecret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return "", err
			}
		}
		return servingSecret.Name, nil
	}

	return reconcileConnectivityCASecret(ctx, namespace, owner, publicCA)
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

func reconcileConnectivityCASecret(ctx core.Context, namespace string, owner *v1beta1.Connectivity, publicCA []byte) (string, error) {
	name := connectivityCASecretName(publicCA)
	key := client.ObjectKey{Namespace: namespace, Name: name}
	var secret corev1.Secret
	err := ctx.GetAPIReader().Get(ctx, key, &secret)
	if apierrors.IsNotFound(err) {
		projection := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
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
	return name, nil
}

func connectivityCASecretName(publicCA []byte) string {
	digest := sha256.Sum256(publicCA)
	return fmt.Sprintf("%s%x", connectivityCASecretPrefix, digest[:20])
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

// connectivitySecurityFields lists the internal TLS and authentication fields
// that the installed delegated CRD serves. The API server prunes any other
// field, so writing one would make every reconciliation look like an update.
type connectivitySecurityFields struct {
	servingSecret bool
	caRef         bool
	internalAuth  bool
}

// apply requires TLS and JWT authentication on the internal calls of a Stack
// installation. The serving Secret name is fixed and set from creation, before
// cert-manager issues the Secret: the Connectivity Operator waits for a missing
// Secret, whereas it runs Core in plaintext when spec.tls is omitted.
func (f connectivitySecurityFields) apply(object *unstructured.Unstructured, issuedSecret string) error {
	if f.internalAuth {
		for _, field := range []string{connectivityAdminAuthField, connectivityConnectorsAuthField} {
			if err := unstructured.SetNestedField(object.Object, true, "spec", field); err != nil {
				return err
			}
		}
	}
	if f.servingSecret {
		if err := unstructured.SetNestedField(object.Object, connectivityAdminTLSSecret, "spec", "tls", connectivityTLSServingSecretField); err != nil {
			return err
		}
		unstructured.RemoveNestedField(object.Object, "spec", "tls", connectivityTLSCARefField)
		return nil
	}
	if f.caRef && issuedSecret != "" {
		return unstructured.SetNestedMap(object.Object, map[string]any{
			"name": issuedSecret,
			"key":  connectivityAdminCAKey,
		}, "spec", "tls", connectivityTLSCARefField)
	}
	return nil
}

func supportedConnectivitySecurityFields(ctx core.Context) (connectivitySecurityFields, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := ctx.GetAPIReader().Get(ctx, client.ObjectKey{Name: "connectivities." + connectivityGVK.Group}, crd)
	if apierrors.IsNotFound(err) {
		return connectivitySecurityFields{}, nil
	}
	if err != nil {
		return connectivitySecurityFields{}, fmt.Errorf("read delegated Connectivity CRD: %w", err)
	}
	for _, version := range crd.Spec.Versions {
		if version.Name == connectivityGVK.Version && version.Served && version.Schema != nil && version.Schema.OpenAPIV3Schema != nil {
			spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
			tls := spec.Properties["tls"]
			ref := tls.Properties[connectivityTLSCARefField]
			return connectivitySecurityFields{
				servingSecret: tls.Properties[connectivityTLSServingSecretField].Type == "string",
				caRef:         ref.Properties["name"].Type == "string" && ref.Properties["key"].Type == "string",
				internalAuth: spec.Properties[connectivityAdminAuthField].Type == "boolean" &&
					spec.Properties[connectivityConnectorsAuthField].Type == "boolean",
			}, nil
		}
	}
	return connectivitySecurityFields{}, nil
}
