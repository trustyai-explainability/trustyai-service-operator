package evalhub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	yamlv3 "gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// ServiceConfig represents the service section in config.yaml
type ServiceConfig struct {
	Port            int                `json:"port"`
	Host            string             `json:"host,omitempty"`
	DisableAuth     bool               `json:"disable_auth,omitempty"`
	TerminationFile string             `json:"termination_file"`
	EvalInitImage   string             `json:"eval_init_image,omitempty"`
	TLSCertFile     string             `json:"tls_cert_file"`
	TLSKeyFile      string             `json:"tls_key_file"`
	Init            *ServiceInitConfig `json:"init,omitempty"`
}

// ServiceInitConfig represents the service.init section in config.yaml.
type ServiceInitConfig struct {
	TestDataTimeout   string `json:"test_data_timeout,omitempty"`
	TestDataSizeLimit string `json:"test_data_size_limit,omitempty"`
}

// DatabaseConfig represents the database configuration in config.yaml
type DatabaseConfig struct {
	Driver       string `json:"driver"`
	URL          string `json:"url,omitempty"`
	MaxOpenConns int    `json:"max_open_conns,omitempty"`
	MaxIdleConns int    `json:"max_idle_conns,omitempty"`
}

// OTELConfig represents the OpenTelemetry configuration in config.yaml.
// Field names match eval-hub internal/eval_hub/config/otel.go.
type OTELConfig struct {
	Enabled                    bool     `json:"enabled"`
	ExporterType               string   `json:"exporter_type,omitempty"`
	ExporterEndpoint           string   `json:"exporter_endpoint,omitempty"`
	ExporterInsecure           bool     `json:"exporter_insecure,omitempty"`
	SamplingRatio              *float64 `json:"sampling_ratio,omitempty"`
	EnableTracing              bool     `json:"enable_tracing,omitempty"`
	TracerTimeout              string   `json:"tracer_timeout,omitempty"`
	TracerBatchInterval        string   `json:"tracer_batch_interval,omitempty"`
	EnableMetrics              bool     `json:"enable_metrics,omitempty"`
	EnableLogs                 bool     `json:"enable_logs,omitempty"`
	EnableJobContainerLogs     bool     `json:"enable_job_container_logs,omitempty"`
	ServiceName                string   `json:"service_name,omitempty"`
	EnableECSResourceDetection bool     `json:"enable_ecs_resource_detection,omitempty"`
	DisableRedirectOTELLogs    bool     `json:"disable_redirect_otel_logs,omitempty"`
	DisableDatabaseOTELScans   bool     `json:"disable_database_otel_scan,omitempty"`
	MetricExportInterval       string   `json:"metric_export_interval,omitempty"`
}

// SecretsMapping represents the secrets mapping configuration in config.yaml
type SecretsMapping struct {
	Dir      string            `json:"dir"`
	Mappings map[string]string `json:"mappings"`
}

// EnvMappings maps environment variable names to config field paths
type EnvMappings map[string]string

// EvalHubClientConfig represents the eval-hub client configuration in config.yaml
type EvalHubClientConfig struct {
	HTTPTimeout        time.Duration `json:"http_timeout"`
	CACertPath         string        `json:"ca_cert_path,omitempty"`
	InsecureSkipVerify bool          `json:"insecure_skip_verify,omitempty"`
}

// SidecarContainerConfig represents the sidecar container configuration in config.yaml
type SidecarContainerConfig struct {
	Image     string                `json:"image,omitempty"`
	Resources *ResourceRequirements `json:"resources,omitempty"`
}

// ResourceRequirements represents the resource requirements for the sidecar container in config.yaml
type ResourceRequirements struct {
	Requests *ResourceRequirementDef `json:"requests,omitempty"`
	Limits   *ResourceRequirementDef `json:"limits,omitempty"`
}

// ResourceRequirementDef represents the resource requirement definition for the sidecar container in config.yaml
type ResourceRequirementDef struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// SidecarConfig represents the sidecar configuration in config.yaml
type SidecarConfig struct {
	BaseURL          string                  `json:"base_url,omitempty"`
	EvalHub          *EvalHubClientConfig    `json:"eval_hub"`
	SidecarContainer *SidecarContainerConfig `json:"sidecar_container,omitempty"`
}

// GenerationConfig configures the collection-generation worker in config.yaml.
type GenerationConfig struct {
	RunnerImage string                      `json:"runner_image"`
	Guardrails  *generationGuardrailsConfig `json:"guardrails,omitempty"`
}

// EvalHubConfig represents the eval-hub configuration structure
type EvalHubConfig struct {
	Service     ServiceConfig    `json:"service"`
	Secrets     *SecretsMapping  `json:"secrets,omitempty"`
	EnvMappings EnvMappings      `json:"env_mappings"`
	Database    *DatabaseConfig  `json:"database"`
	OTEL        *OTELConfig      `json:"otel,omitempty"`
	Prometheus  map[string]any   `json:"prometheus,omitempty"`
	Sidecar     *SidecarConfig   `json:"sidecar,omitempty"`
	Generation  GenerationConfig `json:"generation"`
}

// evalHubConfigMapName returns a ConfigMap name tied to the instance and the
// authorization policy. A new policy therefore gets a new ConfigMap reference,
// so a pod always mounts the auth.yaml matching its pod-template hash.
func evalHubConfigMapName(instance *evalhubv1.EvalHub) string {
	digest := sha256.Sum256([]byte(instance.Namespace + "\x00" + instance.Name + "\x00" + generateAuthConfigData()))
	suffix := fmt.Sprintf("-config-%x", digest[:8])
	name := instance.Name
	if maxNameLength := 253 - len(suffix); len(name) > maxNameLength {
		name = strings.TrimRight(name[:maxNameLength], ".-")
	}
	return name + suffix
}

// reconcileConfigMap creates or updates the ConfigMap for EvalHub configuration.
// Guardrail reconciliation is a separate, production-only step, so this helper
// passes nil explicitly.
func (r *EvalHubReconciler) reconcileConfigMap(ctx context.Context, instance *evalhubv1.EvalHub) error {
	configData, err := r.generateConfigData(ctx, instance, nil)
	if err != nil {
		return fmt.Errorf("failed to generate config data: %w", err)
	}
	return r.reconcileConfigMapWithData(ctx, instance, configData)
}

func (r *EvalHubReconciler) reconcileConfigMapWithData(ctx context.Context, instance *evalhubv1.EvalHub, configData map[string]string) error {
	log := log.FromContext(ctx)
	log.Info("Reconciling ConfigMap", "name", instance.Name)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      evalHubConfigMapName(instance),
			Namespace: instance.Namespace,
		},
	}

	// Check if ConfigMap already exists
	getErr := r.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)
	if getErr != nil && !errors.IsNotFound(getErr) {
		return getErr
	}

	if errors.IsNotFound(getErr) {
		// Create new ConfigMap
		configMap.Data = configData
		if instance.UID != "" {
			if err := controllerutil.SetControllerReference(instance, configMap, r.Scheme); err != nil {
				return err
			}
		}
		log.Info("Creating ConfigMap", "name", configMap.Name)
		return r.Create(ctx, configMap)
	} else {
		// Update existing ConfigMap
		configMap.Data = configData
		log.Info("Updating ConfigMap", "name", configMap.Name)
		return r.Update(ctx, configMap)
	}
}

// generateConfigData generates the configuration data for the ConfigMap. It
// requires the reconciled guardrails argument so a caller cannot silently build a
// config with the generation safety control off: helpers that do not reconcile
// guardrails pass nil explicitly.
func (r *EvalHubReconciler) generateConfigData(ctx context.Context, instance *evalhubv1.EvalHub, guardrails *generationGuardrailsConfig) (map[string]string, error) {
	if err := validateGenerationEnv(instance.Spec.Env); err != nil {
		return nil, err
	}
	evalHubImage, err := images.ResolveImage(ctx, r.Client, images.EvalHubImageKey, r.effectiveOperatorConfigMapName(), r.Namespace, "")
	if err != nil {
		return nil, fmt.Errorf("resolving EvalHub image: %w", err)
	}

	config := EvalHubConfig{
		Service: ServiceConfig{
			Port:            evalHubAppPort,
			Host:            "127.0.0.1",
			DisableAuth:     true,
			TerminationFile: "/tmp/termination-log",
			EvalInitImage:   evalHubImage,
		},
		// #nosec G101 -- environment variable names and the config keys they map to, no credential values
		EnvMappings: EnvMappings{
			"PORT":                        "service.port",
			"API_HOST":                    "service.host",
			"DISABLE_AUTH":                "service.disable_auth",
			"DB_URL":                      "database.url",
			"MLFLOW_TRACKING_URI":         "mlflow.tracking_uri",
			"MLFLOW_CA_CERT_PATH":         "mlflow.ca_cert_path",
			"MLFLOW_INSECURE_SKIP_VERIFY": "mlflow.insecure_skip_verify",
			"MLFLOW_TOKEN_PATH":           "mlflow.token_path",
			"MLFLOW_WORKSPACE":            "mlflow.workspace",
		},
		Prometheus: map[string]any{
			"enabled": true,
		},
		Sidecar: &SidecarConfig{
			BaseURL: sidecarBaseURL,
			EvalHub: &EvalHubClientConfig{
				HTTPTimeout:        30 * time.Second,
				InsecureSkipVerify: false,
			},
			SidecarContainer: &SidecarContainerConfig{
				Image: evalHubImage,
				Resources: &ResourceRequirements{
					Requests: &ResourceRequirementDef{
						CPU:    "200m",
						Memory: "512Mi",
					},
					Limits: &ResourceRequirementDef{
						CPU:    "500m",
						Memory: "2Gi",
					},
				},
			},
		},
		Generation: GenerationConfig{RunnerImage: evalHubImage, Guardrails: guardrails},
	}

	for _, effort := range generationEfforts {
		for _, limit := range generationLimits {
			config.EnvMappings[generationEnvName(effort, limit.field)] = "generation.effort_budget." + effort + "." + limit.field
		}
	}
	config.EnvMappings[generationRetentionEnv] = "generation.retention"
	config.EnvMappings[generationJanitorEnv] = "resource_janitor.interval"

	// Database configuration — always present since the controller validates
	// that spec.database is set before reaching this point.
	if instance.Spec.IsSQLite() {
		config.Database = &DatabaseConfig{
			Driver: "sqlite",
			URL:    "file::eval_hub:?mode=memory&cache=shared",
		}
	} else if instance.Spec.IsPostgreSQL() {
		maxOpen, maxIdle := dbDefaultMaxOpen, dbDefaultMaxIdle
		if instance.Spec.Database.MaxOpenConns > 0 {
			maxOpen = instance.Spec.Database.MaxOpenConns
		}
		if instance.Spec.Database.MaxIdleConns > 0 {
			maxIdle = instance.Spec.Database.MaxIdleConns
		}
		config.Database = &DatabaseConfig{
			Driver:       dbDriver,
			MaxOpenConns: maxOpen,
			MaxIdleConns: maxIdle,
		}
		config.Secrets = &SecretsMapping{
			Dir:      dbSecretMountPath,
			Mappings: map[string]string{dbSecretKey: "database.url"},
		}
	}

	initCfg, err := buildServiceInitConfig(instance.Spec.Init)
	if err != nil {
		return nil, err
	}
	config.Service.Init = initCfg

	// Override OTEL configuration when explicitly configured
	if instance.Spec.IsOTELConfigured() {
		otelCfg, err := buildOTELConfig(instance.Spec.Otel)
		if err != nil {
			return nil, err
		}
		config.OTEL = otelCfg
	}

	// Convert to YAML
	configYAML, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"config.yaml": string(configYAML),
		"auth.yaml":   generateAuthConfigData(),
	}, nil
}

func buildServiceInitConfig(spec *evalhubv1.EvalHubInitSpec) (*ServiceInitConfig, error) {
	if spec == nil {
		return nil, nil
	}
	out := &ServiceInitConfig{}
	if spec.TestDataTimeout != "" {
		d, err := time.ParseDuration(spec.TestDataTimeout)
		if err != nil {
			return nil, fmt.Errorf("invalid init.testDataTimeout %q: %w", spec.TestDataTimeout, err)
		}
		if d < 0 {
			return nil, fmt.Errorf("invalid init.testDataTimeout %q: duration must be greater than, or equal, to zero", spec.TestDataTimeout)
		}
		if d > 0 {
			out.TestDataTimeout = spec.TestDataTimeout
		}
	}
	if spec.TestDataSizeLimit != "" {
		q, err := resource.ParseQuantity(spec.TestDataSizeLimit)
		if err != nil {
			return nil, fmt.Errorf("invalid init.testDataSizeLimit %q: %w", spec.TestDataSizeLimit, err)
		}
		if q.Sign() <= 0 {
			return nil, fmt.Errorf("invalid init.testDataSizeLimit %q: quantity must be greater than zero", spec.TestDataSizeLimit)
		}
		out.TestDataSizeLimit = spec.TestDataSizeLimit
	}
	if out.TestDataTimeout == "" && out.TestDataSizeLimit == "" {
		return nil, nil
	}
	return out, nil
}

func buildOTELConfig(spec *evalhubv1.OTELSpec) (*OTELConfig, error) {
	if spec == nil {
		return nil, fmt.Errorf("otel spec is nil")
	}

	if spec.EnableJobContainerLogs && !spec.EnableLogs {
		return nil, fmt.Errorf("enableJobContainerLogs requires enableLogs to be true")
	}

	otelCfg := &OTELConfig{
		Enabled:                    true,
		ExporterType:               spec.ExporterType,
		ExporterEndpoint:           spec.ExporterEndpoint,
		ExporterInsecure:           spec.ExporterInsecure,
		EnableTracing:              spec.EnableTracing,
		EnableMetrics:              spec.EnableMetrics,
		EnableLogs:                 spec.EnableLogs,
		EnableJobContainerLogs:     spec.EnableJobContainerLogs,
		ServiceName:                spec.ServiceName,
		EnableECSResourceDetection: spec.EnableEcsResourceDetection,
		DisableRedirectOTELLogs:    spec.DisableRedirectOtelLogs,
		DisableDatabaseOTELScans:   spec.DisableDatabaseOtelScans,
	}

	if spec.SamplingRatio != "" {
		ratio, err := strconv.ParseFloat(spec.SamplingRatio, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid samplingRatio %q: %w", spec.SamplingRatio, err)
		}
		otelCfg.SamplingRatio = &ratio
	}

	for _, field := range []struct {
		name  string
		value string
		dest  *string
	}{
		{name: "tracerTimeout", value: spec.TracerTimeout, dest: &otelCfg.TracerTimeout},
		{name: "tracerBatchInterval", value: spec.TracerBatchInterval, dest: &otelCfg.TracerBatchInterval},
		{name: "metricExportInterval", value: spec.MetricExportInterval, dest: &otelCfg.MetricExportInterval},
	} {
		if field.value == "" {
			continue
		}
		if err := validateOTELDuration(field.name, field.value); err != nil {
			return nil, err
		}
		*field.dest = field.value
	}

	return otelCfg, nil
}

func validateOTELDuration(fieldName, value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", fieldName, value, err)
	}
	if d < 0 {
		return fmt.Errorf("invalid %s %q: duration must be greater than, or equal, to zero", fieldName, value)
	}
	return nil
}

func evalHubConfigDataHash(configData map[string]string) string {
	keys := make([]string, 0, len(configData))
	for key := range configData {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, key := range keys {
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(configData[key]))
		_, _ = h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// generateAuthConfigData returns the authorization configuration for the ConfigMap.
// This defines per-endpoint SAR (SubjectAccessReview) policies used for multi-tenancy,
// mapping the X-Tenant header to namespace-scoped RBAC checks.
func generateAuthConfigData() string {
	return `authorization:
  endpoints:
    - path: /api/v1/info
      mappings:
        - methods: [get]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: list
    - path: /api/v1/evaluations/jobs/*/events
      mappings:
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: status-events
                verb: create
    - path: /api/v1/evaluations/jobs/*
      mappings:
        - methods: [get, delete, put, patch]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: "{{.FromMethod}}"
    - path: /api/v1/evaluations/jobs
      mappings:
        - methods: [get]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: list
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: create
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: mlflow.kubeflow.org
                resource: experiments
                verb: create
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: mlflow.kubeflow.org
                resource: experiments
                verb: get
    - path: /api/v1/evaluations/collections/*/clones
      mappings:
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: collections
                verb: create
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: collections
                verb: get
    - path: /api/v1/evaluations/post-processing
      mappings:
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: create
    - path: /api/v1/evaluations/post-processing/*
      mappings:
        - methods: [get, delete]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: "{{.FromMethod}}"
    - path: /api/v1/evaluations/collections/generation
      mappings:
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: create
    - path: /api/v1/evaluations/collections/generation/*
      mappings:
        - methods: [get, delete]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: evaluations
                verb: "{{.FromMethod}}"
    - path: /api/v1/evaluations/collections/*
      mappings:
        - methods: [get, delete, put, patch]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: collections
                verb: "{{.FromMethod}}"
    - path: /api/v1/evaluations/collections
      mappings:
        - methods: [get]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: collections
                verb: list
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: collections
                verb: create
    - path: /api/v1/evaluations/providers/*
      mappings:
        - methods: [get, delete, put, patch]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: providers
                verb: "{{.FromMethod}}"
    - path: /api/v1/evaluations/providers
      mappings:
        - methods: [get]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: providers
                verb: list
        - methods: [post]
          resources:
            - rewrites:
                byHttpHeader:
                  name: X-Tenant
              resourceAttributes:
                namespace: "{{.FromHeader}}"
                apiGroup: trustyai.opendatahub.io
                resource: providers
                verb: create
`
}

// getImageFromConfigMap gets a required image value from the operator's ConfigMap
// Returns error if ConfigMap is not found, key is missing, or value is empty
// This ensures explicit configuration and prevents deployment with unconfigured images
func (r *EvalHubReconciler) getImageFromConfigMap(ctx context.Context, key string) (string, error) {
	log := log.FromContext(ctx)

	if r.Namespace == "" {
		return "", fmt.Errorf("operator namespace not set, cannot retrieve image configuration")
	}

	// Define the key for the ConfigMap
	configMapKey := types.NamespacedName{
		Namespace: r.Namespace,
		Name:      r.effectiveOperatorConfigMapName(),
	}

	// Create an empty ConfigMap object
	var cm corev1.ConfigMap

	// Try to get the ConfigMap
	err := r.Client.Get(ctx, configMapKey, &cm)
	if err != nil {
		if errors.IsNotFound(err) {
			// ConfigMap not found - FAIL deployment with clear error
			return "", fmt.Errorf("required configmap '%s' not found in namespace '%s' - operator configuration missing",
				configMapKey.Name, r.Namespace)
		}
		return "", fmt.Errorf("error reading configmap '%s' in namespace '%s': %w",
			configMapKey.Name, r.Namespace, err)
	}

	log.V(1).Info("Found ConfigMap", "configmap", configMapKey)

	// ConfigMap is found, extract the image
	image, ok := cm.Data[key]
	if !ok {
		// Key not present in the ConfigMap - FAIL deployment
		availableKeys := make([]string, 0, len(cm.Data))
		for k := range cm.Data {
			availableKeys = append(availableKeys, k)
		}
		return "", fmt.Errorf("configmap '%s' does not contain required key '%s' (available keys: %v)",
			configMapKey, key, availableKeys)
	}

	if strings.TrimSpace(image) == "" {
		// Key present but empty - FAIL deployment
		return "", fmt.Errorf("configmap '%s' contains empty value for key '%s' - image must be explicitly configured",
			configMapKey, key)
	}

	log.Info("Successfully retrieved image from ConfigMap",
		"configmap", configMapKey,
		"key", key,
		"image", image)

	return image, nil
}

// validateImageConfiguration validates that the image string is properly formatted
func (r *EvalHubReconciler) validateImageConfiguration(ctx context.Context, image, imageType string) error {
	log := log.FromContext(ctx)

	// Basic validation - ensure image has a registry/repo and tag
	if !strings.Contains(image, ":") {
		log.V(1).Info("Image missing explicit tag, may use 'latest' implicitly", "image", image, "type", imageType)
	}

	// Check for potentially problematic configurations
	if strings.HasSuffix(image, ":latest") {
		log.Info("Warning: using 'latest' tag for container image", "image", image, "type", imageType)
	}

	return nil
}

// reconcileProviderConfigMaps copies provider ConfigMaps from the operator namespace to the
// EvalHub CR's namespace. Only providers listed in instance.Spec.Providers are copied.
// Each source ConfigMap is discovered by the labels:
//   - trustyai.opendatahub.io/evalhub-provider-type=system
//   - trustyai.opendatahub.io/evalhub-provider-name=<name>
//
// In single-tenancy mode, if a system provider is not found in the operator namespace,
// the reconciler falls back to searching for a tenant-labeled provider in the instance
// namespace. This keeps system providers sourced from the trusted operator namespace
// while allowing single-tenancy users to define providers in their own namespace.
//
// Returns the list of created ConfigMap names (for building projected volumes).
func (r *EvalHubReconciler) reconcileProviderConfigMaps(ctx context.Context, instance *evalhubv1.EvalHub) ([]string, error) {
	if len(instance.Spec.Providers) == 0 {
		return nil, nil
	}

	log := log.FromContext(ctx)
	log.Info("Reconciling Provider ConfigMaps", "instance", instance.Name, "providers", instance.Spec.Providers)

	var cmNames []string
	for _, providerName := range instance.Spec.Providers {
		// Look up the source ConfigMap by both labels in the operator namespace
		var sourceList corev1.ConfigMapList
		if err := r.List(ctx, &sourceList,
			client.InNamespace(r.Namespace),
			client.MatchingLabels{
				providerLabel:     "system",
				providerNameLabel: providerName,
			}); err != nil {
			return nil, fmt.Errorf("failed to list provider ConfigMaps for %q in namespace %s: %w", providerName, r.Namespace, err)
		}

		if len(sourceList.Items) == 0 && instance.Spec.IsSingleTenancy() {
			if err := r.List(ctx, &sourceList,
				client.InNamespace(instance.Namespace),
				client.MatchingLabels{
					providerLabel:     providerTenantValue,
					providerNameLabel: providerName,
				}); err != nil {
				return nil, fmt.Errorf("failed to list tenant provider ConfigMaps for %q in namespace %s: %w", providerName, instance.Namespace, err)
			}
			if len(sourceList.Items) > 1 {
				return nil, fmt.Errorf("provider %q is ambiguous: found %d tenant ConfigMaps in namespace %s, expected exactly 1",
					providerName, len(sourceList.Items), instance.Namespace)
			}
		}

		if len(sourceList.Items) == 0 {
			return nil, fmt.Errorf("provider %q not found: no ConfigMap with label %s=%s in namespace %s",
				providerName, providerNameLabel, providerName, r.Namespace)
		}

		src := &sourceList.Items[0]
		targetName := instance.Name + "-provider-" + providerName

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      targetName,
				Namespace: instance.Namespace,
			},
		}

		// Check if ConfigMap already exists
		getErr := r.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)
		if getErr != nil && !errors.IsNotFound(getErr) {
			return nil, getErr
		}

		if errors.IsNotFound(getErr) {
			configMap.Data = src.Data
			if instance.UID != "" {
				if err := controllerutil.SetControllerReference(instance, configMap, r.Scheme); err != nil {
					return nil, err
				}
			}
			log.Info("Creating Provider ConfigMap", "name", targetName, "provider", providerName)
			if err := r.Create(ctx, configMap); err != nil {
				return nil, err
			}
		} else {
			configMap.Data = src.Data
			log.Info("Updating Provider ConfigMap", "name", targetName, "provider", providerName)
			if err := r.Update(ctx, configMap); err != nil {
				return nil, err
			}
		}

		cmNames = append(cmNames, targetName)
	}

	return cmNames, nil
}

// reconcileCollectionConfigMaps copies collection ConfigMaps from the operator namespace to the
// EvalHub CR's namespace. Only collections listed in instance.Spec.Collections are copied.
// Each source ConfigMap is discovered by the labels:
//   - trustyai.opendatahub.io/evalhub-collection-type=system
//   - trustyai.opendatahub.io/evalhub-collection-name=<name>
//
// In single-tenancy mode, if a system collection is not found in the operator namespace,
// the reconciler falls back to searching for a tenant-labeled collection in the instance
// namespace.
//
// Returns the list of created ConfigMap names (for building projected volumes).
func (r *EvalHubReconciler) reconcileCollectionConfigMaps(ctx context.Context, instance *evalhubv1.EvalHub) ([]string, error) {
	overrides, err := collectionOverridesByName(instance.Spec.Collections, instance.Spec.CollectionOverrides)
	if err != nil {
		return nil, err
	}
	if len(instance.Spec.Collections) == 0 {
		return nil, nil
	}

	log := log.FromContext(ctx)
	log.Info("Reconciling Collection ConfigMaps", "instance", instance.Name, "collections", instance.Spec.Collections)

	type renderedCollectionConfigMap struct {
		collectionName string
		targetName     string
		data           map[string]string
	}
	renderedConfigMaps := make([]renderedCollectionConfigMap, 0, len(instance.Spec.Collections))
	for _, collectionName := range instance.Spec.Collections {
		// Look up the source ConfigMap by both labels in the operator namespace
		var sourceList corev1.ConfigMapList
		if err := r.List(ctx, &sourceList,
			client.InNamespace(r.Namespace),
			client.MatchingLabels{
				collectionLabel:     "system",
				collectionNameLabel: collectionName,
			}); err != nil {
			return nil, fmt.Errorf("failed to list collection ConfigMaps for %q in namespace %s: %w", collectionName, r.Namespace, err)
		}

		if len(sourceList.Items) > 1 {
			return nil, fmt.Errorf("collection %q is ambiguous: found %d system ConfigMaps in namespace %s, expected exactly 1",
				collectionName, len(sourceList.Items), r.Namespace)
		}

		isSystemCollection := len(sourceList.Items) == 1
		if len(sourceList.Items) == 0 && instance.Spec.IsSingleTenancy() {
			if err := r.List(ctx, &sourceList,
				client.InNamespace(instance.Namespace),
				client.MatchingLabels{
					collectionLabel:     collectionTenantValue,
					collectionNameLabel: collectionName,
				}); err != nil {
				return nil, fmt.Errorf("failed to list tenant collection ConfigMaps for %q in namespace %s: %w", collectionName, instance.Namespace, err)
			}
			if len(sourceList.Items) > 1 {
				return nil, fmt.Errorf("collection %q is ambiguous: found %d tenant ConfigMaps in namespace %s, expected exactly 1",
					collectionName, len(sourceList.Items), instance.Namespace)
			}
		}

		if len(sourceList.Items) == 0 {
			return nil, fmt.Errorf("collection %q not found: no ConfigMap with label %s=%s in namespace %s",
				collectionName, collectionNameLabel, collectionName, r.Namespace)
		}

		src := &sourceList.Items[0]
		override, hasOverride := overrides[collectionName]
		if hasOverride && !isSystemCollection {
			return nil, fmt.Errorf("collection override for %q requires an operator-packaged system collection", collectionName)
		}
		data, err := renderCollectionConfigMapData(src.Data, collectionName, override.CurationOrder)
		if err != nil {
			return nil, fmt.Errorf("render collection ConfigMap for %q: %w", collectionName, err)
		}
		renderedConfigMaps = append(renderedConfigMaps, renderedCollectionConfigMap{
			collectionName: collectionName,
			targetName:     instance.Name + "-collection-" + collectionName,
			data:           data,
		})
	}

	cmNames := make([]string, 0, len(renderedConfigMaps))
	for _, rendered := range renderedConfigMaps {
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rendered.targetName,
				Namespace: instance.Namespace,
			},
		}
		getErr := r.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)
		if getErr != nil && !errors.IsNotFound(getErr) {
			return nil, getErr
		}

		if errors.IsNotFound(getErr) {
			configMap.Data = rendered.data
			if instance.UID != "" {
				if err := controllerutil.SetControllerReference(instance, configMap, r.Scheme); err != nil {
					return nil, err
				}
			}
			log.Info("Creating Collection ConfigMap", "name", rendered.targetName, "collection", rendered.collectionName)
			if err := r.Create(ctx, configMap); err != nil {
				return nil, err
			}
		} else {
			configMap.Data = rendered.data
			log.Info("Updating Collection ConfigMap", "name", rendered.targetName, "collection", rendered.collectionName)
			if err := r.Update(ctx, configMap); err != nil {
				return nil, err
			}
		}

		cmNames = append(cmNames, rendered.targetName)
	}

	return cmNames, nil
}

func collectionOverridesByName(collections []string, overrides []evalhubv1.SystemCollectionOverride) (map[string]evalhubv1.SystemCollectionOverride, error) {
	selected := make(map[string]struct{}, len(collections))
	for _, collection := range collections {
		selected[collection] = struct{}{}
	}

	byName := make(map[string]evalhubv1.SystemCollectionOverride, len(overrides))
	for _, override := range overrides {
		if strings.TrimSpace(override.Collection) == "" {
			return nil, fmt.Errorf("collection override must specify collection")
		}
		if _, ok := selected[override.Collection]; !ok {
			return nil, fmt.Errorf("collection override for %q does not match a selected collection", override.Collection)
		}
		if _, exists := byName[override.Collection]; exists {
			return nil, fmt.Errorf("duplicate collection override for %q", override.Collection)
		}
		if override.CurationOrder != nil && *override.CurationOrder < 0 {
			return nil, fmt.Errorf("collection override for %q has negative curationOrder", override.Collection)
		}
		byName[override.Collection] = override
	}

	return byName, nil
}

// renderCollectionConfigMapData returns a copy of sourceData with curation_order
// updated only in the YAML document whose id matches collectionName. A nil
// curationOrder retains the packaged data unchanged.
func renderCollectionConfigMapData(sourceData map[string]string, collectionName string, curationOrder *int32) (map[string]string, error) {
	renderedData := make(map[string]string, len(sourceData))
	for key, value := range sourceData {
		renderedData[key] = value
	}
	if curationOrder == nil {
		return renderedData, nil
	}

	matched := 0
	for key, value := range sourceData {
		rendered, matches, err := renderCollectionYAML(value, collectionName, *curationOrder)
		if err != nil {
			return nil, fmt.Errorf("parse data key %q: %w", key, err)
		}
		matched += matches
		if matched > 1 {
			return nil, fmt.Errorf("found multiple collection YAML documents with id %q", collectionName)
		}
		if matches == 1 {
			renderedData[key] = rendered
		}
	}
	if matched == 0 {
		return nil, fmt.Errorf("no collection YAML document with id %q", collectionName)
	}

	return renderedData, nil
}

func renderCollectionYAML(content, collectionName string, curationOrder int32) (string, int, error) {
	decoder := yamlv3.NewDecoder(strings.NewReader(content))
	var output bytes.Buffer
	encoder := yamlv3.NewEncoder(&output)
	encoder.SetIndent(2)

	matches := 0
	for {
		var document yamlv3.Node
		err := decoder.Decode(&document)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", 0, err
		}

		if collectionDocumentID(&document) == collectionName {
			matches++
			if matches > 1 {
				return "", 0, fmt.Errorf("found multiple YAML documents with id %q", collectionName)
			}
			setMappingInt(&document, "curation_order", curationOrder)
		}

		if err := encoder.Encode(&document); err != nil {
			return "", 0, err
		}
	}
	if err := encoder.Close(); err != nil {
		return "", 0, err
	}

	return output.String(), matches, nil
}

func collectionDocumentID(document *yamlv3.Node) string {
	if document.Kind != yamlv3.DocumentNode || len(document.Content) != 1 {
		return ""
	}
	value := mappingValue(document.Content[0], "id")
	if value == nil {
		return ""
	}
	return value.Value
}

func setMappingInt(document *yamlv3.Node, key string, value int32) {
	mapping := document.Content[0]
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(int64(value), 10)}
			return
		}
	}
	mapping.Content = append(mapping.Content,
		&yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!str", Value: key},
		&yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(int64(value), 10)},
	)
}

func mappingValue(mapping *yamlv3.Node, key string) *yamlv3.Node {
	if mapping == nil || mapping.Kind != yamlv3.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// collectionVolumeProjections builds VolumeProjection entries for mounting collection ConfigMaps
// into a single projected volume.
func collectionVolumeProjections(cmNames []string) []corev1.VolumeProjection {
	var projections []corev1.VolumeProjection
	for _, name := range cmNames {
		projections = append(projections, corev1.VolumeProjection{
			ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		})
	}
	return projections
}

// providerVolumeProjections builds VolumeProjection entries for mounting provider ConfigMaps
// into a single projected volume.
func providerVolumeProjections(cmNames []string) []corev1.VolumeProjection {
	var projections []corev1.VolumeProjection
	for _, name := range cmNames {
		projections = append(projections, corev1.VolumeProjection{
			ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		})
	}
	return projections
}

// reconcileTenantProviderConfigMaps discovers provider ConfigMaps in the instance namespace that are
// labeled evalhub-provider-type=tenant. Unlike system CMs, tenant CMs are not copied — they already
// reside in the correct namespace. Returns the names of all matching ConfigMaps.
func (r *EvalHubReconciler) reconcileTenantProviderConfigMaps(ctx context.Context, instance *evalhubv1.EvalHub) ([]string, error) {
	var list corev1.ConfigMapList
	if err := r.List(ctx, &list,
		client.InNamespace(instance.Namespace),
		client.MatchingLabels{providerLabel: providerTenantValue},
	); err != nil {
		return nil, fmt.Errorf("failed to list tenant provider ConfigMaps in namespace %s: %w", instance.Namespace, err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	sort.Strings(names)
	return names, nil
}

// reconcileTenantCollectionConfigMaps discovers collection ConfigMaps in the instance namespace that
// are labeled evalhub-collection-type=tenant. Returns the names of all matching ConfigMaps.
func (r *EvalHubReconciler) reconcileTenantCollectionConfigMaps(ctx context.Context, instance *evalhubv1.EvalHub) ([]string, error) {
	var list corev1.ConfigMapList
	if err := r.List(ctx, &list,
		client.InNamespace(instance.Namespace),
		client.MatchingLabels{collectionLabel: collectionTenantValue},
	); err != nil {
		return nil, fmt.Errorf("failed to list tenant collection ConfigMaps in namespace %s: %w", instance.Namespace, err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	sort.Strings(names)
	return names, nil
}

// reconcileServiceCAConfigMap creates or updates the ConfigMap for service CA certificate injection
// This ConfigMap is used by jobs to mount the service CA certificate for TLS verification
func (r *EvalHubReconciler) reconcileServiceCAConfigMap(ctx context.Context, instance *evalhubv1.EvalHub) error {
	log := log.FromContext(ctx)
	log.Info("Reconciling Service CA ConfigMap", "name", instance.Name)

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name + "-service-ca",
			Namespace: instance.Namespace,
			Annotations: map[string]string{
				// This annotation triggers OpenShift service CA operator to inject the CA certificate
				"service.beta.openshift.io/inject-cabundle": "true",
			},
		},
	}

	// Check if ConfigMap already exists
	getErr := r.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)
	if getErr != nil && !errors.IsNotFound(getErr) {
		return getErr
	}

	if errors.IsNotFound(getErr) {
		// Create new ConfigMap
		// Note: We don't set any data - OpenShift service CA operator will inject service-ca.crt
		configMap.Data = map[string]string{}
		if instance.UID != "" {
			if err := controllerutil.SetControllerReference(instance, configMap, r.Scheme); err != nil {
				return err
			}
		}
		log.Info("Creating Service CA ConfigMap", "name", configMap.Name)
		return r.Create(ctx, configMap)
	} else {
		// Update existing ConfigMap to ensure annotation is present
		if configMap.Annotations == nil {
			configMap.Annotations = make(map[string]string)
		}
		configMap.Annotations["service.beta.openshift.io/inject-cabundle"] = "true"
		log.Info("Updating Service CA ConfigMap", "name", configMap.Name)
		return r.Update(ctx, configMap)
	}
}

// reconcileMLflowCABundleConfigMap builds the merged CA bundle that the eval-hub container
// trusts when connecting to the MLflow tracking server. It concatenates, from the instance
// namespace, the ODH trusted CA bundle (public/system + DSCI-provided CAs), the OpenShift
// service-serving CA (internal *.svc trust), and an optional user-provided CA referenced by
// spec.mlflow.tls.caBundle. MLFLOW_CA_CERT_PATH points at the resulting ConfigMap, so
// MLFLOW_TRACKING_URI can target either the internal Service hostname or the public Route.
// The bundle is regenerated on every reconcile, so CA rotations are picked up automatically.
func (r *EvalHubReconciler) reconcileMLflowCABundleConfigMap(ctx context.Context, instance *evalhubv1.EvalHub) error {
	log := log.FromContext(ctx)
	log.Info("Reconciling MLflow CA bundle ConfigMap", "name", instance.Name)

	var pemBlocks []string

	// Source 1: ODH trusted CA bundle (public/system CAs + any DSCI trustedCABundle additions).
	odhCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: odhTrustedCABundleCMName}, odhCM); err == nil {
		for _, key := range []string{"ca-bundle.crt", "odh-ca-bundle.crt"} {
			if data, ok := odhCM.Data[key]; ok && strings.TrimSpace(data) != "" {
				pemBlocks = append(pemBlocks, data)
			}
		}
	} else if !errors.IsNotFound(err) {
		return fmt.Errorf("reading %s ConfigMap: %w", odhTrustedCABundleCMName, err)
	}

	// Source 2: OpenShift service-serving CA (trust for the in-cluster MLflow *.svc hostname).
	svcCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: openshiftServiceCACMName}, svcCM); err == nil {
		if data, ok := svcCM.Data[serviceCACertFile]; ok && strings.TrimSpace(data) != "" {
			pemBlocks = append(pemBlocks, data)
		}
	} else if !errors.IsNotFound(err) {
		return fmt.Errorf("reading %s ConfigMap: %w", openshiftServiceCACMName, err)
	}

	// Source 3: optional user-provided CA (e.g. the CA signing the MLflow public Route).
	if ref := instance.Spec.MLflowCABundleRef(); ref != nil {
		key := ref.Key
		if key == "" {
			key = mlflowCABundleFile
		}
		userCM := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: ref.Name}, userCM); err != nil {
			// The admin explicitly referenced this ConfigMap, so a missing/unreadable one is an error.
			return fmt.Errorf("reading user MLflow CA bundle ConfigMap %q: %w", ref.Name, err)
		}
		data, ok := userCM.Data[key]
		if !ok || strings.TrimSpace(data) == "" {
			return fmt.Errorf("user MLflow CA bundle ConfigMap %q has no PEM data at key %q", ref.Name, key)
		}
		pemBlocks = append(pemBlocks, data)
	}

	if len(pemBlocks) == 0 {
		// No CA sources found (e.g. non-OpenShift cluster). Still create an (empty) bundle so the
		// deployment's MLFLOW_CA_CERT_PATH mount is always satisfiable; log so this is diagnosable.
		log.Info("No CA sources found for MLflow CA bundle; creating empty bundle", "name", instance.Name)
	}
	merged := strings.Join(pemBlocks, "\n")

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name + mlflowCABundleCMSuffix,
			Namespace: instance.Namespace,
		},
	}

	getErr := r.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)
	if getErr != nil && !errors.IsNotFound(getErr) {
		return getErr
	}

	if errors.IsNotFound(getErr) {
		configMap.Data = map[string]string{mlflowCABundleFile: merged}
		if instance.UID != "" {
			if err := controllerutil.SetControllerReference(instance, configMap, r.Scheme); err != nil {
				return err
			}
		}
		log.Info("Creating MLflow CA bundle ConfigMap", "name", configMap.Name)
		return r.Create(ctx, configMap)
	}

	configMap.Data = map[string]string{mlflowCABundleFile: merged}
	log.Info("Updating MLflow CA bundle ConfigMap", "name", configMap.Name)
	return r.Update(ctx, configMap)
}
