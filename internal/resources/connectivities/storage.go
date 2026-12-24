package connectivities

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	. "github.com/formancehq/operator/v3/internal/core"
	"github.com/formancehq/operator/v3/internal/resources/databases"
	"github.com/formancehq/operator/v3/internal/resources/resourcereferences"
	"github.com/formancehq/operator/v3/internal/resources/settings"
)

const (
	// connectivityStorageCondition reports why a configured PostgreSQL setting
	// was not applied to the delegated Connectivity. It is absent otherwise.
	connectivityStorageCondition = "ConnectivityStorage"
	// connectivityCRDName is the CustomResourceDefinition of connectivityGVK.
	connectivityCRDName = "connectivities.connectivity.formance.com"
	// connectivityServiceAccountReference names the ResourceReference that
	// formerly copied the Core ServiceAccount into the stack namespace.
	connectivityServiceAccountReference = "connectivity-service-account"
	postgresUsernameKey                 = "username"
	postgresPasswordKey                 = "password"
	defaultPostgresPort                 = 5432
	coreIAMRoleAnnotation               = "eks.amazonaws.com/role-arn"
)

// connectivityConnectionPool mirrors the modules.<module>.database.connection-pool
// setting read by databases.GetPostgresEnvVars.
type connectivityConnectionPool struct {
	MaxIdle     string `json:"max-idle,omitempty"`
	MaxIdleTime string `json:"max-idle-time,omitempty"`
	MaxOpen     string `json:"max-open,omitempty"`
	MaxLifetime string `json:"max-lifetime,omitempty"`
}

// connectivityRuntimeConfig contains the delegated Core account and storage
// settings managed by the Stack Operator.
type connectivityRuntimeConfig struct {
	storage     map[string]any
	annotations map[string]string
}

// resolveConnectivityRuntimeConfig projects the role from the provisioned
// PostgreSQL ServiceAccount onto the operator-managed Core account.
func resolveConnectivityRuntimeConfig(ctx Context, stack *v1beta1.Stack, connectivity *v1beta1.Connectivity) (desired connectivityRuntimeConfig, pending string, err error) {
	connectivity.GetConditions().Delete(v1beta1.ConditionTypeMatch(connectivityStorageCondition))

	uri, err := settings.GetURL(ctx, stack.Name, "postgres", "connectivity", "uri")
	if err != nil {
		return desired, "", err
	}
	var databaseServiceAccount string
	if uri != nil {
		databaseServiceAccount, err = settings.GetAWSServiceAccount(ctx, stack.Name)
		if err != nil {
			return desired, "", err
		}
		missing, err := missingConnectivityCRDFields(ctx, requiredConnectivityStorageFields(uri, databaseServiceAccount != ""))
		if err != nil {
			return desired, "", err
		}
		if len(missing) > 0 {
			markConnectivityStorageUnsupported(ctx, connectivity, missing)
			uri = nil
		} else if databaseServiceAccount != "" {
			missing, err := missingConnectivityCRDFields(ctx, [][]string{{"serviceAccount", "annotations"}})
			if err != nil {
				return desired, "", err
			}
			if len(missing) > 0 {
				return desired, "upgrade the delegated Connectivity CRD to support spec.serviceAccount.annotations for PostgreSQL IAM", nil
			}
		}
	}

	if err := resourcereferences.Delete(ctx, connectivity, connectivityServiceAccountReference); err != nil {
		return desired, "", err
	}
	if uri == nil {
		return desired, "", nil
	}
	database, err := databases.Create(ctx, stack, connectivity)
	if err != nil {
		return desired, "", err
	}
	if !database.Status.Ready {
		return desired, "waiting for the connectivity database to be ready", nil
	}

	iam := databaseServiceAccount != ""
	postgresql, err := connectivityPostgresSpec(ctx, stack.Name, database, iam)
	if err != nil {
		return desired, "", err
	}
	if iam {
		var account corev1.ServiceAccount
		key := types.NamespacedName{Namespace: stack.Name, Name: databaseServiceAccount}
		if err := ctx.GetAPIReader().Get(ctx, key, &account); err != nil {
			if apierrors.IsNotFound(err) {
				return desired, "waiting for the PostgreSQL provisioner's ServiceAccount", nil
			}
			return desired, "", err
		}
		role := account.Annotations[coreIAMRoleAnnotation]
		if role == "" || !account.DeletionTimestamp.IsZero() {
			return desired, fmt.Sprintf("waiting for ServiceAccount %s to have a live %s annotation for PostgreSQL IAM", key, coreIAMRoleAnnotation), nil
		}
		desired.annotations = map[string]string{coreIAMRoleAnnotation: role}
	}
	desired.storage = map[string]any{"postgresql": postgresql}
	return desired, "", nil
}

func markConnectivityStorageUnsupported(ctx Context, connectivity *v1beta1.Connectivity, missing []string) {
	message := fmt.Sprintf("postgres.connectivity.uri is set but the installed connectivity.formance.com Connectivity CRD has no %s. Connectivity runs without PostgreSQL storage", strings.Join(missing, ", "))
	log.FromContext(ctx).Info(message)
	// True keeps the module ready for stacks that inherit postgres.*.uri.
	connectivity.GetConditions().AppendOrReplace(v1beta1.Condition{
		Type:               connectivityStorageCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: connectivity.GetGeneration(),
		LastTransitionTime: metav1.Now(),
		Reason:             "StorageUnsupported",
		Message:            message,
	}, v1beta1.ConditionTypeMatch(connectivityStorageCondition))
}

// requiredConnectivityStorageFields lists the fields the delegated CRD must support.
func requiredConnectivityStorageFields(uri *v1beta1.URI, iam bool) [][]string {
	fields := [][]string{{"storage", "postgresql"}}
	if iam {
		return append(fields, []string{"storage", "postgresql", "aws", "iam"})
	}
	if _, hasPassword := uri.User.Password(); hasPassword && uri.Query().Get("secret") == "" {
		fields = append(fields, []string{"storage", "postgresql", "auth", "password"})
	}
	return fields
}

// missingConnectivityCRDFields returns the fields absent from the served
// connectivityGVK schema. The API server prunes unknown fields, so writing them
// to an older CRD would be silently dropped and re-applied on every reconcile.
func missingConnectivityCRDFields(ctx Context, fields [][]string) ([]string, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := ctx.GetAPIReader().Get(ctx, types.NamespacedName{Name: connectivityCRDName}, crd); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("reading the %s CRD: %w", connectivityCRDName, err)
		}
	}
	var spec *apiextensionsv1.JSONSchemaProps
	for _, version := range crd.Spec.Versions {
		if version.Name == connectivityGVK.Version && version.Served && version.Schema != nil && version.Schema.OpenAPIV3Schema != nil {
			if props, ok := version.Schema.OpenAPIV3Schema.Properties["spec"]; ok {
				spec = &props
			}
			break
		}
	}
	missing := make([]string, 0)
	for _, field := range fields {
		if !schemaHasField(spec, field) {
			missing = append(missing, "spec."+strings.Join(field, "."))
		}
	}
	return missing, nil
}

func schemaHasField(schema *apiextensionsv1.JSONSchemaProps, path []string) bool {
	for _, name := range path {
		if schema == nil {
			return false
		}
		next, ok := schema.Properties[name]
		if !ok {
			return false
		}
		schema = &next
	}
	return schema != nil
}

// applyConnectivityRuntimeConfig writes the account and storage fields owned by
// the Stack Operator. It preserves the CRD's defaulted autoUpgrade value.
func applyConnectivityRuntimeConfig(object *unstructured.Unstructured, desired connectivityRuntimeConfig) error {
	if err := applyConnectivityServiceAccount(object, desired); err != nil {
		return err
	}
	if desired.storage == nil {
		unstructured.RemoveNestedField(object.Object, "spec", "storage")
		return nil
	}
	storage := runtime.DeepCopyJSON(desired.storage)
	if autoUpgrade, found, err := unstructured.NestedFieldCopy(object.Object, "spec", "storage", "postgresql", "autoUpgrade"); err != nil {
		return err
	} else if found {
		if err := unstructured.SetNestedField(storage, autoUpgrade, "postgresql", "autoUpgrade"); err != nil {
			return err
		}
	}
	return unstructured.SetNestedMap(object.Object, storage, "spec", "storage")
}

func applyConnectivityServiceAccount(object *unstructured.Unstructured, desired connectivityRuntimeConfig) error {
	account, _, err := unstructured.NestedMap(object.Object, "spec", "serviceAccount")
	if err != nil {
		return err
	}
	if account == nil {
		account = map[string]any{}
	}
	delete(account, "name")
	delete(account, "annotations")
	if len(desired.annotations) > 0 {
		if err := unstructured.SetNestedStringMap(account, desired.annotations, "annotations"); err != nil {
			return err
		}
	}
	unstructured.RemoveNestedField(object.Object, "spec", "serviceAccountName")
	if len(account) == 0 {
		unstructured.RemoveNestedField(object.Object, "spec", "serviceAccount")
		return nil
	}
	return unstructured.SetNestedMap(object.Object, account, "spec", "serviceAccount")
}

// connectivityPostgresSpec maps a ready Database to spec.storage.postgresql.
func connectivityPostgresSpec(ctx Context, stackName string, database *v1beta1.Database, iam bool) (map[string]any, error) {
	uri := database.Status.URI
	// The port is always explicit: omitting it would let the CRD default
	// differ from the desired map and update the resource on every reconcile.
	port := int64(defaultPostgresPort)
	if raw := uri.Port(); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("parsing postgres port %q: %w", raw, err)
		}
		port = value
	}
	postgresql := map[string]any{
		"host":     uri.Hostname(),
		"port":     port,
		"database": database.Status.Database,
	}
	if args := databases.BuildPostgresQueryString(uri.Query()); args != "" {
		postgresql["additionalArgs"] = args
	}
	if iam {
		postgresql["aws"] = map[string]any{"iam": true}
	}

	auth, err := connectivityPostgresAuth(uri, iam)
	if err != nil {
		return nil, err
	}
	if auth != nil {
		postgresql["auth"] = auth
	}

	pool, err := connectivityPostgresConnectionPool(ctx, stackName)
	if err != nil {
		return nil, err
	}
	if pool != nil {
		postgresql["connectionPool"] = pool
	}
	return postgresql, nil
}

// connectivityPostgresAuth maps the URI credentials. A ?secret= Secret is
// referenced as is, so Core receives its username and password keys verbatim.
// Inline credentials stay inline, decoded from the URI userinfo. With AWS IAM
// the password is a token generated by Core, so only the inline username is
// kept.
func connectivityPostgresAuth(uri *v1beta1.URI, iam bool) (map[string]any, error) {
	username := uri.User.Username()
	password, hasPassword := uri.User.Password()
	secretName := uri.Query().Get("secret")

	if iam {
		if username == "" {
			return nil, fmt.Errorf("IAM authentication requires an inline username in postgres.connectivity.uri: Connectivity does not read the IAM user from a Secret")
		}
		return map[string]any{"username": username}, nil
	}
	if secretName != "" {
		return map[string]any{
			"usernameSecretKeyRef": map[string]any{"name": secretName, "key": postgresUsernameKey},
			"passwordSecretKeyRef": map[string]any{"name": secretName, "key": postgresPasswordKey},
		}, nil
	}
	if username == "" {
		return nil, nil
	}
	auth := map[string]any{"username": username}
	if hasPassword {
		auth["password"] = password
	}
	return auth, nil
}

func connectivityPostgresConnectionPool(ctx Context, stackName string) (map[string]any, error) {
	config, err := settings.GetAs[connectivityConnectionPool](ctx, stackName, "modules", "connectivity", "database", "connection-pool")
	if err != nil {
		return nil, err
	}
	pool := map[string]any{}
	if config.MaxOpen != "" {
		value, err := strconv.ParseInt(config.MaxOpen, 10, 32)
		if err != nil || value < 0 {
			return nil, fmt.Errorf("cannot parse max-open value %q", config.MaxOpen)
		}
		pool["maxOpenConns"] = value
	}
	if config.MaxIdle != "" {
		value, err := strconv.ParseInt(config.MaxIdle, 10, 32)
		if err != nil || value < 0 {
			return nil, fmt.Errorf("cannot parse max-idle value %q", config.MaxIdle)
		}
		pool["maxIdleConns"] = value
	}
	if config.MaxIdleTime != "" {
		if _, err := time.ParseDuration(config.MaxIdleTime); err != nil {
			return nil, fmt.Errorf("cannot parse max-idle-time value %q: %w", config.MaxIdleTime, err)
		}
		pool["connMaxIdleTime"] = config.MaxIdleTime
	}
	if config.MaxLifetime != "" {
		if _, err := time.ParseDuration(config.MaxLifetime); err != nil {
			return nil, fmt.Errorf("cannot parse max-lifetime value %q: %w", config.MaxLifetime, err)
		}
		pool["connMaxLifetime"] = config.MaxLifetime
	}
	if len(pool) == 0 {
		return nil, nil
	}
	return pool, nil
}
