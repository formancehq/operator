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
	// copies the Core ServiceAccount into the stack namespace.
	connectivityServiceAccountReference = "connectivity-service-account"
	postgresUsernameKey                 = "username"
	postgresPasswordKey                 = "password"
	defaultPostgresPort                 = 5432
)

// connectivityConnectionPool mirrors the modules.<module>.database.connection-pool
// setting read by databases.GetPostgresEnvVars.
type connectivityConnectionPool struct {
	MaxIdle     string `json:"max-idle,omitempty"`
	MaxIdleTime string `json:"max-idle-time,omitempty"`
	MaxOpen     string `json:"max-open,omitempty"`
	MaxLifetime string `json:"max-lifetime,omitempty"`
}

// connectivityStorageSpec is the part of the delegated Connectivity spec owned
// by the PostgreSQL integration.
type connectivityStorageSpec struct {
	// storage is spec.storage; nil removes it.
	storage map[string]any
	// serviceAccountName is spec.serviceAccountName; empty removes it.
	serviceAccountName string
}

// resolveConnectivityStorage returns the desired storage part of the delegated
// Connectivity. It returns an empty spec, without creating a Database, when the
// stack has no postgres.connectivity.uri setting (directly or through
// postgres.*.uri) or when the installed connectivity CRD cannot carry the
// required fields. pending is set while a dependency is not ready yet.
func resolveConnectivityStorage(ctx Context, stack *v1beta1.Stack, connectivity *v1beta1.Connectivity) (desired connectivityStorageSpec, pending string, err error) {
	connectivity.GetConditions().Delete(v1beta1.ConditionTypeMatch(connectivityStorageCondition))

	// Gate before databases.Create: the Database reconciler requires the URI
	// setting and would otherwise fail forever for stacks that never asked for
	// PostgreSQL.
	uri, err := settings.GetURL(ctx, stack.Name, "postgres", "connectivity", "uri")
	if err != nil {
		return desired, "", err
	}
	if uri == nil {
		return desired, "", resourcereferences.Delete(ctx, connectivity, connectivityServiceAccountReference)
	}

	serviceAccount, err := connectivityServiceAccount(ctx, stack.Name)
	if err != nil {
		return desired, "", err
	}

	missing, err := missingConnectivityCRDFields(ctx, requiredConnectivityStorageFields(uri, serviceAccount))
	if err != nil {
		return desired, "", err
	}
	if len(missing) > 0 {
		message := fmt.Sprintf("postgres.connectivity.uri is set but the installed connectivity.formance.com Connectivity CRD has no %s; Connectivity runs without PostgreSQL storage", strings.Join(missing, ", "))
		log.FromContext(ctx).Info(message)
		// True keeps the module ready: an older connectivity operator must not
		// block stacks that only inherit the setting from postgres.*.uri.
		connectivity.GetConditions().AppendOrReplace(v1beta1.Condition{
			Type:               connectivityStorageCondition,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: connectivity.GetGeneration(),
			LastTransitionTime: metav1.Now(),
			Reason:             "StorageUnsupported",
			Message:            message,
		}, v1beta1.ConditionTypeMatch(connectivityStorageCondition))
		return desired, "", resourcereferences.Delete(ctx, connectivity, connectivityServiceAccountReference)
	}

	if serviceAccount == "" {
		if err := resourcereferences.Delete(ctx, connectivity, connectivityServiceAccountReference); err != nil {
			return desired, "", err
		}
	} else if _, err := resourcereferences.Create(ctx, connectivity, connectivityServiceAccountReference, serviceAccount, &corev1.ServiceAccount{}); err != nil {
		if IsApplicationError(err) {
			return desired, fmt.Sprintf("waiting for the ServiceAccount %q to be available in the stack namespace", serviceAccount), nil
		}
		return desired, "", err
	}

	database, err := databases.Create(ctx, stack, connectivity)
	if err != nil {
		return desired, "", err
	}
	if !database.Status.Ready {
		return desired, "waiting for the connectivity database to be ready", nil
	}

	postgresql, err := connectivityPostgresSpec(ctx, stack.Name, database, serviceAccount != "")
	if err != nil {
		return desired, "", err
	}
	return connectivityStorageSpec{
		storage:            map[string]any{"postgresql": postgresql},
		serviceAccountName: serviceAccount,
	}, "", nil
}

// connectivityServiceAccount returns the ServiceAccount Connectivity Core runs
// with: modules.connectivity.service-account when set, else the stack-wide
// aws.service-account used by the other modules.
func connectivityServiceAccount(ctx Context, stackName string) (string, error) {
	serviceAccount, err := settings.GetStringOrEmpty(ctx, stackName, "modules", "connectivity", "service-account")
	if err != nil || serviceAccount != "" {
		return serviceAccount, err
	}
	return settings.GetAWSServiceAccount(ctx, stackName)
}

// requiredConnectivityStorageFields lists the delegated CRD fields, relative to
// spec, that the desired configuration writes.
func requiredConnectivityStorageFields(uri *v1beta1.URI, serviceAccount string) [][]string {
	fields := [][]string{{"storage", "postgresql"}}
	if serviceAccount != "" {
		return append(fields,
			[]string{"serviceAccountName"},
			[]string{"storage", "postgresql", "aws", "iam"},
		)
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

// applyConnectivityStorage writes the desired storage part of the delegated
// spec, removing the fields it does not set. autoUpgrade is left to the
// connectivity CRD default; an existing (defaulted) value is kept so replacing
// the map does not report a change on every reconcile.
func applyConnectivityStorage(object *unstructured.Unstructured, desired connectivityStorageSpec) error {
	if desired.serviceAccountName == "" {
		unstructured.RemoveNestedField(object.Object, "spec", "serviceAccountName")
	} else if err := unstructured.SetNestedField(object.Object, desired.serviceAccountName, "spec", "serviceAccountName"); err != nil {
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
