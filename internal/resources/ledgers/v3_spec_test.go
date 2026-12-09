package ledgers

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	ledgerv1alpha1 "github.com/formancehq/ledger/misc/operator/api/v1alpha1"

	"github.com/formancehq/operator/v3/api/formance.com/v1beta1"
	"github.com/formancehq/operator/v3/internal/core"
	"github.com/formancehq/operator/v3/internal/resources/auths"
	"github.com/formancehq/operator/v3/internal/resources/settings"
)

func TestComposeLedgerV3ClusterSpec(t *testing.T) {
	t.Parallel()

	base := &ledgerv1alpha1.ClusterSpec{
		ClusterID:             "chosen-id",
		Image:                 ledgerv1alpha1.ImageSpec{PullPolicy: corev1.PullAlways},
		ClusterPolicyRevision: pointerTo(int64(2)),
		MetadataMaxEntries:    pointerTo(int64(256)),
		Monitoring: &ledgerv1alpha1.MonitoringConfig{
			Pyroscope:      &ledgerv1alpha1.PyroscopeConfig{Enabled: true, ServerAddress: "http://pyroscope"},
			FlightRecorder: &ledgerv1alpha1.FlightRecorderConfig{Enabled: true, MinAge: "30s"},
			Metrics:        &ledgerv1alpha1.MetricsConfig{KeepInMemory: pointerTo(true)},
			Logs:           &ledgerv1alpha1.LogsConfig{Level: "warn"},
		},
		Auth: &ledgerv1alpha1.AuthorizationConfig{
			ScopeMapping:    map[string][]string{"ledger:read": {"ledger:accounts:read"}},
			AnonymousScopes: []string{"*:read"},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		ExtraEnv: []corev1.EnvVar{
			{Name: "BASE_ONLY", Value: "kept"},
			{Name: "SHARED", Value: "base"},
		},
		PodAnnotations: map[string]string{"base": "kept"},
		AdditionalLabels: map[string]string{
			"base":                       "kept",
			"app.kubernetes.io/name":     "configuration-name",
			"app.kubernetes.io/instance": "configuration-instance",
			ledgerV3PreviewLabel:         "false",
		},
		NodeSelector: map[string]string{"disk": "nvme"},
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
			MaxSkew:           2,
			TopologyKey:       "configuration.example/failure-domain",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
		}},
		ServiceAccount: ledgerv1alpha1.ServiceAccountSpec{
			Annotations: map[string]string{"eks.amazonaws.com/role-arn": "role"},
		},
	}

	actual, err := composeLedgerV3ClusterSpec(base, ledgerV3SpecOverrides{
		ImageRepository:  "registry.example/ledger",
		ImageTag:         "v3.0.0",
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}},
		Replicas:         5,
		InstanceName:     "stack0",
		Debug:            true,
		TLSSecretName:    "stack0-ledger-v3-tls",
		TLSCAHash:        "ca-hash",
		Preview:          true,
		Resources: &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
		},
		ExtraEnv: []corev1.EnvVar{
			{Name: "SHARED", Value: "operator"},
			{Name: "OPERATOR_ONLY", Value: "added"},
		},
		Monitoring: &settings.OpenTelemetryConfiguration{
			ServiceName: "ledger",
			Attributes:  map[string]string{"stack": "stack0", "pod-name": "$(POD_NAME)"},
			Traces:      &settings.OpenTelemetrySignalConfiguration{Endpoint: "otel", Port: "4318", Insecure: true, Mode: "http"},
			Metrics:     &settings.OpenTelemetrySignalConfiguration{Endpoint: "otel", Port: "4318", Insecure: true, Mode: "http"},
			Logs:        &settings.OpenTelemetrySignalConfiguration{Endpoint: "logs", Port: "4317", Mode: "grpc"},
		},
		Auth: &auths.ProtectedAuthConfiguration{
			Issuer:               "https://auth.example",
			Issuers:              []string{"https://issuer.example"},
			ReadKeySetMaxRetries: 7,
			CheckScopes:          true,
			Service:              "ledger",
		},
		ServiceAccountName:        "ledger-aws",
		TopologySpreadConstraints: pointerTo(true),
	})
	require.NoError(t, err)

	require.Equal(t, "registry.example/ledger", actual.Image.Repository)
	require.Equal(t, "v3.0.0", actual.Image.Tag)
	require.Equal(t, corev1.PullAlways, actual.Image.PullPolicy)
	require.Equal(t, int32(5), *actual.Replicas)
	require.Equal(t, "chosen-id", actual.ClusterID)
	require.True(t, actual.Debug)
	require.Equal(t, "stack0-ledger-v3-tls", actual.TLS.SecretName)
	require.Equal(t, "ca-hash", actual.PodAnnotations[ledgerV3TLSCAHashAnnotation])
	require.Equal(t, "kept", actual.PodAnnotations["base"])
	require.Equal(t, "kept", actual.AdditionalLabels["base"])
	require.Equal(t, "ledger-v3-preview", actual.AdditionalLabels["app.kubernetes.io/name"])
	require.Equal(t, "stack0", actual.AdditionalLabels["app.kubernetes.io/instance"])
	require.Equal(t, "true", actual.AdditionalLabels[ledgerV3PreviewLabel])
	require.Equal(t, "nvme", actual.NodeSelector["disk"])
	require.Equal(t, base.TopologySpreadConstraints, actual.TopologySpreadConstraints)
	require.Equal(t, "2", actual.Resources.Limits.Cpu().String())
	require.Empty(t, actual.Resources.Requests)
	require.Equal(t, []corev1.EnvVar{
		{Name: "BASE_ONLY", Value: "kept"},
		{Name: "SHARED", Value: "operator"},
		{Name: "OPERATOR_ONLY", Value: "added"},
	}, actual.ExtraEnv)

	require.True(t, actual.Monitoring.Pyroscope.Enabled)
	require.Equal(t, "30s", actual.Monitoring.FlightRecorder.MinAge)
	require.Equal(t, int64(2), *actual.ClusterPolicyRevision)
	require.Equal(t, int64(256), *actual.MetadataMaxEntries)
	require.True(t, *actual.Monitoring.Metrics.KeepInMemory)
	require.Equal(t, "warn", actual.Monitoring.Logs.Level)
	require.Equal(t, "ledger", actual.Monitoring.ServiceName)
	require.Equal(t, "pod-name=$(POD_NAME),stack=stack0", actual.Monitoring.Attributes)
	require.Equal(t, "otel", actual.Monitoring.Traces.Endpoint)
	require.Equal(t, "true", actual.Monitoring.Traces.Insecure)
	require.Equal(t, "true", actual.Monitoring.Traces.Batch)
	require.True(t, *actual.Monitoring.Metrics.Runtime)

	require.Equal(t, []string{"*:read"}, actual.Auth.AnonymousScopes)
	require.Equal(t, []string{"ledger:accounts:read"}, actual.Auth.ScopeMapping["ledger:read"])
	require.Equal(t, "https://auth.example", actual.Auth.Issuer)
	require.True(t, *actual.Auth.Enabled)
	require.True(t, *actual.Auth.CheckScopes)
	require.Equal(t, int32(7), *actual.Auth.ReadKeySetMaxRetries)
	require.Equal(t, "ledger-aws", actual.ServiceAccount.Name)
	require.False(t, *actual.ServiceAccount.Create)
	require.Equal(t, "role", actual.ServiceAccount.Annotations["eks.amazonaws.com/role-arn"])

	// Composition must not mutate the shared configuration stored in Kubernetes.
	require.Equal(t, "base", base.ExtraEnv[1].Value)
	require.Empty(t, base.Image.Repository)
}

func TestPreserveLedgerV3ClusterID(t *testing.T) {
	t.Parallel()
	child := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"clusterID": "generated-id"},
	}}
	desired := map[string]interface{}{"replicas": int64(3)}
	require.NoError(t, preserveLedgerV3ClusterID(child, desired, ""))
	require.Equal(t, "generated-id", desired["clusterID"])

	explicit := map[string]interface{}{"clusterID": "chosen-id"}
	require.NoError(t, preserveLedgerV3ClusterID(child, explicit, "chosen-id"))
	require.Equal(t, "chosen-id", explicit["clusterID"])
}

func TestComposeLedgerV3ClusterSpecPreservesOptionalBaseValues(t *testing.T) {
	t.Parallel()

	base := &ledgerv1alpha1.ClusterSpec{
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "base-registry"}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		Auth: &ledgerv1alpha1.AuthorizationConfig{Enabled: pointerTo(true), Issuer: "https://external.example"},
		Monitoring: &ledgerv1alpha1.MonitoringConfig{
			ServiceName: "configuration-service",
			Pyroscope:   &ledgerv1alpha1.PyroscopeConfig{Enabled: true},
		},
		AdditionalLabels: map[string]string{
			"app.kubernetes.io/name":     "configuration-name",
			"app.kubernetes.io/instance": "configuration-instance",
			ledgerV3PreviewLabel:         "true",
		},
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
			MaxSkew:           2,
			TopologyKey:       "configuration.example/failure-domain",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
		}},
	}
	actual, err := composeLedgerV3ClusterSpec(base, ledgerV3SpecOverrides{
		ImageRepository: "ledger",
		ImageTag:        "latest",
		Replicas:        3,
		InstanceName:    "stack0",
		TLSSecretName:   "tls",
	})
	require.NoError(t, err)

	require.Equal(t, "base-registry", actual.ImagePullSecrets[0].Name)
	require.Equal(t, "512Mi", actual.Resources.Requests.Memory().String())
	require.Equal(t, "https://external.example", actual.Auth.Issuer)
	require.Equal(t, base.TopologySpreadConstraints, actual.TopologySpreadConstraints)
	require.Equal(t, "ledger", actual.Monitoring.ServiceName)
	require.True(t, actual.Monitoring.Pyroscope.Enabled)
	require.Equal(t, "ledger", actual.AdditionalLabels["app.kubernetes.io/name"])
	require.Equal(t, "stack0", actual.AdditionalLabels["app.kubernetes.io/instance"])
	require.Empty(t, actual.ClusterID)
	require.NotContains(t, actual.AdditionalLabels, ledgerV3PreviewLabel)
}

func TestComposeLedgerV3ClusterSpecDisablesConfiguredTopologySpreadConstraints(t *testing.T) {
	t.Parallel()

	base := &ledgerv1alpha1.ClusterSpec{
		TopologySpreadConstraints: defaultLedgerV3TopologySpreadConstraints(nil),
	}
	actual, err := composeLedgerV3ClusterSpec(base, ledgerV3SpecOverrides{
		ImageRepository:           "ledger",
		ImageTag:                  "latest",
		Replicas:                  3,
		InstanceName:              "stack0",
		TLSSecretName:             "tls",
		TopologySpreadConstraints: pointerTo(false),
	})
	require.NoError(t, err)

	require.Nil(t, actual.TopologySpreadConstraints)
	require.NotEmpty(t, base.TopologySpreadConstraints)
}

func TestComposeLedgerV3ClusterSpecAppliesDefaultTopologySpreadConstraints(t *testing.T) {
	t.Parallel()

	actual, err := composeLedgerV3ClusterSpec(&ledgerv1alpha1.ClusterSpec{}, ledgerV3SpecOverrides{
		ImageRepository:           "ledger",
		ImageTag:                  "latest",
		Replicas:                  3,
		InstanceName:              "stack0",
		TLSSecretName:             "tls",
		TopologySpreadConstraints: pointerTo(true),
	})
	require.NoError(t, err)

	require.Equal(t, []corev1.TopologySpreadConstraint{
		{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.ScheduleAnyway},
		{MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.DoNotSchedule},
	}, actual.TopologySpreadConstraints)
}

func TestComposeLedgerV3ClusterSpecAppliesTopologySpreadMinDomains(t *testing.T) {
	t.Parallel()

	actual, err := composeLedgerV3ClusterSpec(&ledgerv1alpha1.ClusterSpec{}, ledgerV3SpecOverrides{
		ImageRepository:           "ledger",
		ImageTag:                  "latest",
		Replicas:                  3,
		InstanceName:              "stack0",
		TLSSecretName:             "tls",
		TopologySpreadConstraints: pointerTo(true),
		TopologySpreadMinDomains:  pointerTo(int32(3)),
	})
	require.NoError(t, err)

	require.Equal(t, []corev1.TopologySpreadConstraint{
		{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.DoNotSchedule, MinDomains: pointerTo(int32(3))},
		{MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.DoNotSchedule},
	}, actual.TopologySpreadConstraints)
}

func TestComposeLedgerV3ClusterSpecKeepsConfiguredTopologySpreadConstraints(t *testing.T) {
	t.Parallel()

	base := &ledgerv1alpha1.ClusterSpec{
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       corev1.LabelTopologyZone,
			WhenUnsatisfiable: corev1.DoNotSchedule,
			MinDomains:        pointerTo(int32(2)),
		}},
	}
	actual, err := composeLedgerV3ClusterSpec(base, ledgerV3SpecOverrides{
		ImageRepository:           "ledger",
		ImageTag:                  "latest",
		Replicas:                  3,
		InstanceName:              "stack0",
		TLSSecretName:             "tls",
		TopologySpreadConstraints: pointerTo(true),
		TopologySpreadMinDomains:  pointerTo(int32(3)),
	})
	require.NoError(t, err)

	require.Equal(t, base.TopologySpreadConstraints, actual.TopologySpreadConstraints)
}

func TestComposeLedgerV3ClusterSpecRejectsOversizedAuthRetries(t *testing.T) {
	t.Parallel()

	_, err := composeLedgerV3ClusterSpec(&ledgerv1alpha1.ClusterSpec{}, ledgerV3SpecOverrides{
		Auth: &auths.ProtectedAuthConfiguration{ReadKeySetMaxRetries: int(^uint32(0)>>1) + 1},
	})
	require.ErrorContains(t, err, "must fit in int32")
}

// Since v3.0.0-rc.6 the ledger-operator rejects an extraEnv entry named DEBUG,
// because it generates DEBUG from spec.debug. The Stack debug flag must reach
// the Cluster through spec.debug only, and a DEBUG entry from the
// LedgerConfiguration must not reach extraEnv either.
func TestComposeLedgerV3ClusterSpecCarriesDebugOnlyInTypedField(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		stackDebug  bool
		ledgerDebug bool
		dev         bool
		baseEnv     []corev1.EnvVar
		wantBaseEnv []corev1.EnvVar
	}{
		{name: "no debug"},
		{name: "stack debug", stackDebug: true},
		{name: "ledger debug", ledgerDebug: true},
		{name: "stack and ledger debug with dev", stackDebug: true, ledgerDebug: true, dev: true},
		{
			name:       "configuration DEBUG is dropped and its other entries are kept",
			stackDebug: true,
			baseEnv: []corev1.EnvVar{
				{Name: "BEFORE", Value: "1"},
				{Name: "DEBUG", Value: "false"},
				{Name: "AFTER", Value: "2"},
			},
			wantBaseEnv: []corev1.EnvVar{
				{Name: "BEFORE", Value: "1"},
				{Name: "AFTER", Value: "2"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stack := &v1beta1.Stack{}
			stack.Name = "stack0"
			stack.Spec.Debug = tc.stackDebug
			stack.Spec.Dev = tc.dev
			ledger := &v1beta1.Ledger{}
			ledger.Spec.Debug = tc.ledgerDebug
			base := &ledgerv1alpha1.ClusterSpec{ExtraEnv: tc.baseEnv}

			actual, err := composeLedgerV3ClusterSpec(base, ledgerV3SpecOverrides{
				ImageTag:     "v3.0.0-rc.6",
				Replicas:     3,
				InstanceName: stack.Name,
				Debug:        ledgerV3Debug(stack, ledger),
				ExtraEnv:     core.GetDevEnvVars(stack, ledger),
			})
			require.NoError(t, err)

			require.Equal(t, tc.stackDebug || tc.ledgerDebug, actual.Debug)
			require.Equal(t, append(tc.wantBaseEnv,
				corev1.EnvVar{Name: "DEV", Value: strconv.FormatBool(tc.dev)},
				corev1.EnvVar{Name: "STACK", Value: "stack0"},
			), actual.ExtraEnv)
			// The base configuration is not mutated.
			require.Equal(t, tc.baseEnv, base.ExtraEnv)
		})
	}
}
