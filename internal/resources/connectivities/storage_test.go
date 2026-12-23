package connectivities

import (
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
	"github.com/formancehq/operator/v3/internal/resources/settings"
)

// connectivityCRD returns the delegated Connectivity CRD, with or without the
// fields written by the PostgreSQL integration.
func connectivityCRD(withStorage bool) *apiextensionsv1.CustomResourceDefinition {
	object := func(properties map[string]apiextensionsv1.JSONSchemaProps) apiextensionsv1.JSONSchemaProps {
		return apiextensionsv1.JSONSchemaProps{Type: "object", Properties: properties}
	}
	str := apiextensionsv1.JSONSchemaProps{Type: "string"}
	spec := object(map[string]apiextensionsv1.JSONSchemaProps{
		"ledgerAddress": str,
		"serviceAccount": object(map[string]apiextensionsv1.JSONSchemaProps{
			"name":        str,
			"annotations": {Type: "object", AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{Schema: &str}},
		}),
	})
	if withStorage {
		spec.Properties["storage"] = object(map[string]apiextensionsv1.JSONSchemaProps{
			"postgresql": object(map[string]apiextensionsv1.JSONSchemaProps{
				"host": str,
				"auth": object(map[string]apiextensionsv1.JSONSchemaProps{"username": str, "password": str}),
				"aws":  object(map[string]apiextensionsv1.JSONSchemaProps{"iam": {Type: "boolean"}}),
			}),
		})
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: connectivityCRDName},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: connectivityGVK.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: connectivityGVK.Kind, Plural: "connectivities"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: connectivityGVK.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec": spec,
					}},
				},
			}},
		},
	}
}

// readyConnectivityDatabase returns the Database the databases reconciler
// would have provisioned for the stack0 Connectivity from the given URI.
func readyConnectivityDatabase(t *testing.T, uri string) *v1beta1.Database {
	t.Helper()
	parsed, err := v1beta1.ParseURL(uri)
	if err != nil {
		t.Fatal(err)
	}
	database := &v1beta1.Database{}
	database.Name = core.GetObjectName("stack0", "connectivity")
	database.Spec.Stack = "stack0"
	database.Spec.Service = "connectivity"
	database.Status.Ready = true
	database.Status.URI = parsed
	database.Status.Database = core.GetObjectName("stack0", "connectivity")
	return database
}

func newStorageTestModules() (*v1beta1.Stack, *v1beta1.Connectivity) {
	stack := &v1beta1.Stack{ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: types.UID("stack-uid")}}
	connectivity := &v1beta1.Connectivity{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1beta1.GroupVersion.String(), Kind: "Connectivity"},
		ObjectMeta: metav1.ObjectMeta{Name: "stack0", UID: types.UID("connectivity-uid")},
	}
	connectivity.Spec.Stack = stack.Name
	return stack, connectivity
}

// reconcileStorage runs Reconcile up to the delegated Connectivity write and
// returns the context and its spec.storage (nil when absent).
func reconcileStorage(t *testing.T, objects ...client.Object) (credsTestContext, *v1beta1.Connectivity, map[string]any, error) {
	ctx, connectivity, delegated, err := reconcileDelegated(t, objects...)
	if delegated == nil {
		return ctx, connectivity, nil, err
	}
	storage, _, nestedErr := unstructured.NestedMap(delegated.Object, "spec", "storage")
	if nestedErr != nil {
		t.Fatal(nestedErr)
	}
	return ctx, connectivity, storage, err
}

// reconcileDelegated runs Reconcile and returns the delegated Connectivity, or
// nil when it was not written.
func reconcileDelegated(t *testing.T, objects ...client.Object) (credsTestContext, *v1beta1.Connectivity, *unstructured.Unstructured, error) {
	t.Helper()
	previous := connectivityAvailable
	connectivityAvailable = true
	t.Cleanup(func() { connectivityAvailable = previous })

	ledger, credentials := newReadyLedgerPrerequisites()
	ctx := newReconcileTestContext(t, append([]client.Object{ledger, credentials, newStackGateway("stack0")}, objects...)...)
	stack, connectivity := newStorageTestModules()

	err := Reconcile(ctx, stack, connectivity, "v1.0.0")

	delegated := newDelegatedConnectivity(stack.Name)
	if getErr := ctx.GetClient().Get(ctx, client.ObjectKey{Namespace: stack.Name, Name: connectivityDelegatedName}, delegated); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return ctx, connectivity, nil, err
		}
		t.Fatalf("get delegated Connectivity: %v", getErr)
	}
	return ctx, connectivity, delegated, err
}

func connectivityDatabaseExists(t *testing.T, ctx credsTestContext) bool {
	t.Helper()
	err := ctx.GetClient().Get(ctx, client.ObjectKey{Name: core.GetObjectName("stack0", "connectivity")}, &v1beta1.Database{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestConnectivityStorageAbsentWithoutPostgresSetting(t *testing.T) {
	ctx, _, storage, err := reconcileStorage(t, connectivityCRD(true))
	if !core.IsApplicationError(err) {
		t.Fatalf("Reconcile() returned %v, want pending on the unready delegated resource", err)
	}
	if storage != nil {
		t.Fatalf("spec.storage = %#v, want absent without a postgres setting", storage)
	}
	if connectivityDatabaseExists(t, ctx) {
		t.Fatal("a Database was created without a postgres setting")
	}
}

func TestConnectivityStorageSkippedWhenCRDHasNoStorage(t *testing.T) {
	setting := settings.New("pg", "postgres.*.uri", "postgresql://db.example:5432?secret=pg", "stack0")
	ctx, connectivity, storage, err := reconcileStorage(t, connectivityCRD(false), setting)
	if !core.IsApplicationError(err) {
		t.Fatalf("Reconcile() returned %v, want pending on the unready delegated resource", err)
	}
	if storage != nil {
		t.Fatalf("spec.storage = %#v, want absent on a CRD without spec.storage", storage)
	}
	if connectivityDatabaseExists(t, ctx) {
		t.Fatal("a Database was created although the CRD cannot carry spec.storage")
	}
	condition := connectivity.GetConditions().Get(connectivityStorageCondition)
	if condition == nil || condition.Reason != "StorageUnsupported" || condition.Status != metav1.ConditionTrue {
		t.Fatalf("storage condition = %#v, want True/StorageUnsupported", condition)
	}
}

func TestConnectivityStorageWaitsForDatabase(t *testing.T) {
	setting := settings.New("pg", "postgres.connectivity.uri", "postgresql://db.example:5432?secret=pg", "stack0")
	ctx, connectivity, storage, err := reconcileStorage(t, connectivityCRD(true), setting)
	if !core.IsApplicationError(err) {
		t.Fatalf("Reconcile() returned %v, want pending while the Database is not ready", err)
	}
	if storage != nil {
		t.Fatalf("spec.storage = %#v, want unset before the Database is ready", storage)
	}
	if !connectivityDatabaseExists(t, ctx) {
		t.Fatal("the connectivity Database was not created")
	}
	condition := connectivity.GetConditions().Get(connectivityReadyCondition)
	if condition == nil || condition.Reason != "StoragePending" || !strings.Contains(condition.Message, "database") {
		t.Fatalf("ready condition = %#v, want StoragePending on the database", condition)
	}
}

func TestConnectivityStorageReferencesURISecret(t *testing.T) {
	uri := "postgresql://db.example:6432?secret=pg-creds&disableSSLMode=true&secretCredentialsEncoding=raw"
	setting := settings.New("pg", "postgres.connectivity.uri", uri, "stack0")
	_, _, storage, _ := reconcileStorage(t, connectivityCRD(true), setting, readyConnectivityDatabase(t, uri))

	want := map[string]any{"postgresql": map[string]any{
		"host":           "db.example",
		"port":           int64(6432),
		"database":       "stack0-connectivity",
		"additionalArgs": "sslmode=disable",
		"auth": map[string]any{
			"usernameSecretKeyRef": map[string]any{"name": "pg-creds", "key": "username"},
			"passwordSecretKeyRef": map[string]any{"name": "pg-creds", "key": "password"},
		},
	}}
	if !reflect.DeepEqual(storage, want) {
		t.Fatalf("spec.storage = %#v, want %#v", storage, want)
	}
}

func TestConnectivityStorageKeepsDecodedInlineCredentials(t *testing.T) {
	uri := "postgresql://app%40user:p%40ss%20w@db.example?sslmode=require"
	setting := settings.New("pg", "postgres.connectivity.uri", uri, "stack0")
	_, _, storage, _ := reconcileStorage(t, connectivityCRD(true), setting, readyConnectivityDatabase(t, uri))

	want := map[string]any{"postgresql": map[string]any{
		"host":           "db.example",
		"port":           int64(5432),
		"database":       "stack0-connectivity",
		"additionalArgs": "sslmode=require",
		"auth":           map[string]any{"username": "app@user", "password": "p@ss w"},
	}}
	if !reflect.DeepEqual(storage, want) {
		t.Fatalf("spec.storage = %#v, want %#v", storage, want)
	}
}

func TestConnectivityStorageCatalogueAccountPreservesPasswordAuthentication(t *testing.T) {
	uri := "postgresql://db.example:5432?secret=postgres-credentials"
	_, _, delegated, err := reconcileDelegated(t, connectivityCRD(true),
		settings.New("pg", "postgres.connectivity.uri", uri, "stack0"),
		settings.New("sa", "modules.connectivity.service-account-annotations", "formance.com/example=enabled", "stack0"),
		readyConnectivityDatabase(t, uri),
	)
	if delegated == nil {
		t.Fatalf("delegated Connectivity was not written: %v", err)
	}
	if got, _, _ := unstructured.NestedStringMap(delegated.Object, "spec", "serviceAccount", "annotations"); got["formance.com/example"] != "enabled" {
		t.Fatalf("spec.serviceAccount.annotations = %v", got)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(delegated.Object, "spec", "storage", "postgresql", "aws"); found {
		t.Fatal("catalogue access must preserve password authentication")
	}
	if got, _, _ := unstructured.NestedString(delegated.Object, "spec", "storage", "postgresql", "auth", "passwordSecretKeyRef", "name"); got != "postgres-credentials" {
		t.Fatalf("password Secret = %q, want postgres-credentials", got)
	}
}

func TestConnectivityCoreServiceAccountAnnotations(t *testing.T) {
	const annotationSetting = "modules.connectivity.service-account-annotations"
	const roleAnnotation = "eks.amazonaws.com/role-arn"
	const role = "arn:aws:iam::123456789012:role/connectivity"
	annotations := settings.New("annotations", annotationSetting, roleAnnotation+"="+role+",formance.com/example=enabled", "stack0")

	t.Run("without PostgreSQL", func(t *testing.T) {
		ctx, _, delegated, err := reconcileDelegated(t, connectivityCRD(false), annotations.DeepCopy())
		if delegated == nil {
			t.Fatalf("delegated Connectivity was not written: %v", err)
		}
		got, _, err := unstructured.NestedStringMap(delegated.Object, "spec", "serviceAccount", "annotations")
		want := map[string]string{roleAnnotation: role, "formance.com/example": "enabled"}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("managed ServiceAccount annotations = %v, %v; want %v", got, err, want)
		}
		if connectivityDatabaseExists(t, ctx) {
			t.Fatal("account configuration created a Database without PostgreSQL")
		}
	})

	t.Run("preserves Database IAM and uses the managed Core account", func(t *testing.T) {
		uri := "postgresql://iam_user@db.example:5432"
		ctx, _, delegated, err := reconcileDelegated(t, connectivityCRD(true), annotations.DeepCopy(),
			settings.New("pg", "postgres.connectivity.uri", uri, "stack0"),
			settings.New("aws", "aws.service-account", "aws-role", "stack0"),
			readyConnectivityDatabase(t, uri),
		)
		if delegated == nil {
			t.Fatalf("delegated Connectivity was not written: %v", err)
		}
		iam, _, err := unstructured.NestedBool(delegated.Object, "spec", "storage", "postgresql", "aws", "iam")
		if err != nil || !iam {
			t.Fatalf("Database IAM mode = %v, %v; want true", iam, err)
		}
		got, _, err := unstructured.NestedStringMap(delegated.Object, "spec", "serviceAccount", "annotations")
		if err != nil || got[roleAnnotation] != role {
			t.Fatalf("managed ServiceAccount annotations = %v, %v", got, err)
		}
		if _, found, err := unstructured.NestedString(delegated.Object, "spec", "serviceAccount", "name"); err != nil || found {
			t.Fatalf("managed Core must omit account name (found=%v, error=%v)", found, err)
		}
		if err := ctx.GetClient().Get(ctx, client.ObjectKey{Name: "stack0-" + connectivityServiceAccountReference}, &v1beta1.ResourceReference{}); !apierrors.IsNotFound(err) {
			t.Fatalf("managed Core account must not request the AWS account copy: %v", err)
		}
	})

}

func TestConnectivityCoreServiceAccountWaitsForAnnotationsSupport(t *testing.T) {
	crd := connectivityCRD(false)
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	delete(spec.Properties["serviceAccount"].Properties, "annotations")

	_, connectivity, delegated, err := reconcileDelegated(t, crd,
		settings.New("sa", "modules.connectivity.service-account-annotations", "formance.com/example=enabled", "stack0"),
	)
	if delegated != nil || !core.IsApplicationError(err) {
		t.Fatalf("Reconcile() = %v; want pending without writing the delegate", err)
	}
	condition := connectivity.GetConditions().Get(connectivityReadyCondition)
	if condition == nil || !strings.Contains(condition.Message, "upgrade the delegated Connectivity CRD to support spec.serviceAccount.annotations") {
		t.Fatalf("ready condition = %#v, want the missing nested field", condition)
	}
}

func TestConnectivityStorageWaitsForIAMRoleAnnotation(t *testing.T) {
	uri := "postgresql://iam_user@db.example:5432"
	ctx, connectivity, storage, err := reconcileStorage(t, connectivityCRD(true),
		settings.New("pg", "postgres.connectivity.uri", uri, "stack0"),
		settings.New("aws", "aws.service-account", "aws-role", "stack0"),
	)
	if !core.IsApplicationError(err) {
		t.Fatalf("Reconcile() returned %v, want pending until the IAM role is configured", err)
	}
	if storage != nil {
		t.Fatalf("spec.storage = %#v, want unset before the IAM role is configured", storage)
	}
	if connectivityDatabaseExists(t, ctx) {
		t.Fatal("the Database must wait for the IAM role configuration")
	}
	if condition := connectivity.GetConditions().Get(connectivityReadyCondition); condition == nil || condition.Reason != "StoragePending" {
		t.Fatalf("ready condition = %#v, want StoragePending", condition)
	}
}

func TestConnectivityStorageSkippedWhenCRDLacksInlinePassword(t *testing.T) {
	crd := connectivityCRD(true)
	auth := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["storage"].Properties["postgresql"].Properties["auth"]
	delete(auth.Properties, "password")
	uri := "postgresql://user:secret@db.example:5432"
	ctx, connectivity, storage, _ := reconcileStorage(t, crd, settings.New("pg", "postgres.connectivity.uri", uri, "stack0"))
	if storage != nil || connectivityDatabaseExists(t, ctx) {
		t.Fatalf("spec.storage = %#v; storage must be skipped without spec.storage.postgresql.auth.password", storage)
	}
	condition := connectivity.GetConditions().Get(connectivityStorageCondition)
	if condition == nil || !strings.Contains(condition.Message, "spec.storage.postgresql.auth.password") {
		t.Fatalf("storage condition = %#v, want the missing auth.password field", condition)
	}
}

func TestConnectivityStorageRejectsIAMWithoutInlineUsername(t *testing.T) {
	uri := "postgresql://db.example:5432?secret=pg-creds"
	_, connectivity, storage, err := reconcileStorage(t, connectivityCRD(true),
		settings.New("pg", "postgres.connectivity.uri", uri, "stack0"),
		settings.New("aws", "aws.service-account", "aws-role", "stack0"),
		settings.New("sa", "modules.connectivity.service-account-annotations", "eks.amazonaws.com/role-arn=arn:aws:iam::123456789012:role/connectivity", "stack0"),
		readyConnectivityDatabase(t, uri),
	)
	if err == nil || !strings.Contains(err.Error(), "inline username") {
		t.Fatalf("Reconcile() returned %v, want the inline username error", err)
	}
	if storage != nil {
		t.Fatalf("spec.storage = %#v, want unset on a rejected configuration", storage)
	}
	if condition := connectivity.GetConditions().Get(connectivityReadyCondition); condition == nil || condition.Reason != "StorageResolveFailed" {
		t.Fatalf("ready condition = %#v, want StorageResolveFailed", condition)
	}
}

func TestConnectivityStorageMapsConnectionPool(t *testing.T) {
	uri := "postgresql://db.example:5432?secret=pg-creds"
	_, _, storage, _ := reconcileStorage(t, connectivityCRD(true),
		settings.New("pg", "postgres.connectivity.uri", uri, "stack0"),
		settings.New("pool", "modules.connectivity.database.connection-pool",
			"max-open=20, max-idle=5, max-idle-time=30s, max-lifetime=5m", "stack0"),
		readyConnectivityDatabase(t, uri),
	)

	pool, _, err := unstructured.NestedMap(storage, "postgresql", "connectionPool")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"maxOpenConns":    int64(20),
		"maxIdleConns":    int64(5),
		"connMaxIdleTime": "30s",
		"connMaxLifetime": "5m",
	}
	if !reflect.DeepEqual(pool, want) {
		t.Fatalf("connectionPool = %#v, want %#v", pool, want)
	}
}

func TestApplyConnectivityRuntimeConfigKeepsDefaultedAutoUpgrade(t *testing.T) {
	object := newDelegatedConnectivity("stack0")
	if err := unstructured.SetNestedField(object.Object, true, "spec", "storage", "postgresql", "autoUpgrade"); err != nil {
		t.Fatal(err)
	}
	desired := connectivityRuntimeConfig{
		storage:     map[string]any{"postgresql": map[string]any{"host": "db.example"}},
		annotations: map[string]string{"formance.com/example": "enabled"},
	}
	if err := applyConnectivityRuntimeConfig(object, desired); err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedMap(object.Object, "spec", "storage")
	want := map[string]any{"postgresql": map[string]any{"host": "db.example", "autoUpgrade": true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("spec.storage = %#v, want %#v", got, want)
	}
	if _, found := desired.storage["postgresql"].(map[string]any)["autoUpgrade"]; found {
		t.Fatal("applyConnectivityRuntimeConfig mutated the desired map")
	}

	if err := applyConnectivityRuntimeConfig(object, connectivityRuntimeConfig{}); err != nil {
		t.Fatal(err)
	}
	for _, field := range [][]string{{"spec", "storage"}, {"spec", "serviceAccount"}, {"spec", "serviceAccountName"}} {
		if _, found, _ := unstructured.NestedFieldNoCopy(object.Object, field...); found {
			t.Fatalf("%v must be removed when PostgreSQL is not configured", field)
		}
	}
}

func TestApplyConnectivityServiceAccountReplacesOnlyOwnedFields(t *testing.T) {
	object := newDelegatedConnectivity("stack0")
	if err := unstructured.SetNestedField(object.Object, "legacy-name", "spec", "serviceAccountName"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(object.Object, map[string]any{
		"name": "old-external", "other": true,
		"annotations": map[string]any{"old": "remove"},
	}, "spec", "serviceAccount"); err != nil {
		t.Fatal(err)
	}
	desired := connectivityRuntimeConfig{annotations: map[string]string{"new": "set"}}
	if err := applyConnectivityRuntimeConfig(object, desired); err != nil {
		t.Fatal(err)
	}
	got, _, err := unstructured.NestedMap(object.Object, "spec", "serviceAccount")
	if err != nil || !reflect.DeepEqual(got, map[string]any{"other": true, "annotations": map[string]any{"new": "set"}}) {
		t.Fatalf("serviceAccount after switch = %v, %v", got, err)
	}
	if _, found, err := unstructured.NestedFieldNoCopy(object.Object, "spec", "serviceAccountName"); err != nil || found {
		t.Fatalf("legacy serviceAccountName still present (found=%v, error=%v)", found, err)
	}
	if err := applyConnectivityRuntimeConfig(object, connectivityRuntimeConfig{}); err != nil {
		t.Fatal(err)
	}
	got, _, err = unstructured.NestedMap(object.Object, "spec", "serviceAccount")
	if err != nil || !reflect.DeepEqual(got, map[string]any{"other": true}) {
		t.Fatalf("serviceAccount after settings removal = %v, %v", got, err)
	}
}
