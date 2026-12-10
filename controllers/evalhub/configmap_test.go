package evalhub

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

var _ = Describe("EvalHub ConfigMap", func() {
	const (
		testNamespacePrefix = "evalhub-configmap-test"
		evalHubName         = "configmap-evalhub"
	)

	var (
		testNamespace string
		namespace     *corev1.Namespace
		evalHub       *evalhubv1.EvalHub
		reconciler    *EvalHubReconciler
	)

	BeforeEach(func() {
		// Create unique namespace name to avoid conflicts
		testNamespace = fmt.Sprintf("%s-%d", testNamespacePrefix, time.Now().UnixNano())

		// Create test namespace
		namespace = createNamespace(testNamespace)
		Expect(k8sClient.Create(ctx, namespace)).Should(Succeed())

		// Create EvalHub instance
		evalHub = createEvalHubInstance(evalHubName, testNamespace)
		Expect(k8sClient.Create(ctx, evalHub)).Should(Succeed())

		// Setup reconciler
		reconciler, _ = setupReconciler(testNamespace)
	})

	AfterEach(func() {
		// Clean up resources in namespace first
		cleanupResourcesInNamespace(testNamespace, evalHub, nil)

		// Then delete namespace
		deleteNamespace(namespace)

		// Reset variables
		evalHub = nil
		namespace = nil
	})

	Context("When reconciling configmap", func() {
		It("should include an auth-policy hash in the configmap name", func() {
			digest := sha256.Sum256([]byte(testNamespace + "\x00" + evalHubName + "\x00" + generateAuthConfigData()))
			wantSuffix := fmt.Sprintf("-config-%x", digest[:8])
			name := evalHubConfigMapName(evalHub)
			Expect(strings.HasSuffix(name, wantSuffix)).To(BeTrue())
			Expect(len(name)).To(BeNumerically("<=", 253))
		})

		It("should create configmap with correct specifications", func() {
			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying configmap exists")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(evalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Checking configmap specifications")
			Expect(configMap.Name).To(Equal(evalHubConfigMapName(evalHub)))
			Expect(configMap.Namespace).To(Equal(testNamespace))

			// Check owner reference
			Expect(configMap.OwnerReferences).To(HaveLen(1))
			Expect(configMap.OwnerReferences[0].Name).To(Equal(evalHub.Name))
			Expect(configMap.OwnerReferences[0].Kind).To(Equal("EvalHub"))
		})

		It("should contain required configuration files", func() {
			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := waitForConfigMap(evalHubConfigMapName(evalHub), testNamespace)

			By("Checking required keys exist")
			Expect(configMap.Data).To(HaveKey("config.yaml"))
		})

		It("should have valid YAML configuration", func() {
			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := waitForConfigMap(evalHubConfigMapName(evalHub), testNamespace)

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())
		})

		It("uses the resolved service image and exposes generation overrides through spec.env", func() {
			image := "registry.example/evalhub@sha256:" + strings.Repeat("a", 64)
			GinkgoT().Setenv(images.RelatedImageEvalHub, image)
			override := corev1.EnvVar{Name: "EVALHUB_GENERATION_STANDARD_MAX_TOOL_CALLS", Value: "80"}
			evalHub.Spec.Env = append(evalHub.Spec.Env, override)

			data, err := reconciler.generateConfigData(ctx, evalHub, nil)
			Expect(err).NotTo(HaveOccurred())
			var config EvalHubConfig
			Expect(yaml.Unmarshal([]byte(data["config.yaml"]), &config)).To(Succeed())

			Expect(config.Generation.RunnerImage).To(Equal(image))
			Expect(config.Service.EvalInitImage).To(Equal(image))
			Expect(config.Sidecar.SidecarContainer.Image).To(Equal(image))
			for _, effort := range []string{"low", "standard", "high"} {
				for _, limit := range []string{
					"max_iterations", "max_model_calls", "max_tool_calls",
					"max_total_tokens", "max_output_tokens", "max_duration",
				} {
					env := "EVALHUB_GENERATION_" + strings.ToUpper(effort+"_"+limit)
					Expect(config.EnvMappings).To(HaveKeyWithValue(env, "generation.effort_budget."+effort+"."+limit))
				}
			}
			Expect(config.EnvMappings).To(HaveKeyWithValue("EVALHUB_COLLECTION_GENERATION_RETENTION", "generation.retention"))
			Expect(config.EnvMappings).To(HaveKeyWithValue("EVALHUB_RESOURCE_JANITOR_INTERVAL", "resource_janitor.interval"))
			Expect(config.EnvMappings).NotTo(HaveKey("EVALHUB_COLLECTION_GENERATION_RUNNER_IMAGE"))

			spec, err := reconciler.buildDeploymentSpecWithConfigData(ctx, evalHub, nil, nil, nil, nil, data)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec.Template.Spec.Containers[0].Image).To(Equal(image))
			Expect(spec.Template.Spec.Containers[0].Env).To(ContainElement(override))
		})

		It("should update existing configmap", func() {
			By("Creating initial configmap")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting initial configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(evalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Manually modifying configmap data")
			configMap.Data["config.yaml"] = "bad: data"
			err = k8sClient.Update(ctx, configMap)
			Expect(err).NotTo(HaveOccurred())

			// Store resource version after manual change
			initialResourceVersion := configMap.ResourceVersion

			By("Reconciling configmap again")
			err = reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying configmap is updated")
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(evalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			// Resource version should change when configmap is updated
			Expect(configMap.ResourceVersion).NotTo(Equal(initialResourceVersion))
			Expect(configMap.Data["config.yaml"]).NotTo(Equal("bad: data"))
		})
	})

	Context("When handling edge cases and errors", func() {
		It("should create configmap even when EvalHub instance is not persisted", func() {
			By("Creating configmap for non-persisted EvalHub")
			nonPersistedEvalHub := &evalhubv1.EvalHub{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-persisted",
					Namespace: testNamespace,
				},
			}

			By("Attempting to reconcile configmap")
			err := reconciler.reconcileConfigMap(ctx, nonPersistedEvalHub)
			Expect(err).NotTo(HaveOccurred(), "reconcileConfigMap should succeed with non-persisted EvalHub as it only needs metadata")

			By("Verifying configmap was created")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(nonPersistedEvalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred(), "configmap should be created successfully")
			Expect(configMap.OwnerReferences).To(BeEmpty())
		})

		It("should handle configmap creation in non-existent namespace", func() {
			By("Creating EvalHub in non-existent namespace")
			badEvalHub := createEvalHubInstance("bad-configmap-evalhub", "non-existent-namespace")

			By("Attempting to reconcile configmap")
			badReconciler, _ := setupReconciler("non-existent-namespace")
			err := badReconciler.reconcileConfigMap(ctx, badEvalHub)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("When database is configured", func() {
		It("should include database and secrets sections in config.yaml", func() {
			By("Creating EvalHub with database config")
			dbEvalHub := createEvalHubInstanceWithDB("db-configmap-evalhub", testNamespace, "evalhub-db-credentials")
			Expect(k8sClient.Create(ctx, dbEvalHub)).Should(Succeed())
			defer k8sClient.Delete(ctx, dbEvalHub)

			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, dbEvalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(dbEvalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())

			By("Checking database section")
			Expect(config.Database).NotTo(BeNil())
			Expect(config.Database.Driver).To(Equal("pgx"))
			Expect(config.Database.MaxOpenConns).To(Equal(25))
			Expect(config.Database.MaxIdleConns).To(Equal(5))

			By("Checking secrets section")
			Expect(config.Secrets).NotTo(BeNil())
			Expect(config.Secrets.Dir).To(Equal("/etc/evalhub/secrets"))
			Expect(config.Secrets.Mappings).To(HaveKeyWithValue("db-url", "database.url"))
		})

		It("should configure sqlite when type is sqlite", func() {
			By("Creating EvalHub with sqlite config")
			sqliteEvalHub := createEvalHubInstanceWithSQLite("sqlite-configmap-evalhub", testNamespace)
			Expect(k8sClient.Create(ctx, sqliteEvalHub)).Should(Succeed())
			defer k8sClient.Delete(ctx, sqliteEvalHub)

			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, sqliteEvalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(sqliteEvalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())

			By("Checking sqlite database section")
			Expect(config.Database).NotTo(BeNil())
			Expect(config.Database.Driver).To(Equal("sqlite"))
			Expect(config.Database.URL).NotTo(BeEmpty())
			Expect(config.Secrets).To(BeNil())
		})

		It("should not include database section when database is not configured", func() {
			By("Reconciling configmap for standard EvalHub (no DB)")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(evalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())

			By("Checking database and secrets sections are absent")
			Expect(config.Database).To(BeNil())
			Expect(config.Secrets).To(BeNil())
		})
	})

	Context("When OTEL is configured", func() {
		It("should include otel section in config.yaml", func() {
			By("Creating EvalHub with OTEL config")
			otelEvalHub := createEvalHubInstance("otel-configmap-evalhub", testNamespace)
			otelEvalHub.Spec.Otel = &evalhubv1.OTELSpec{
				ExporterType:     "otlp-grpc",
				ExporterEndpoint: "otel-collector:4317",
				ExporterInsecure: true,
				SamplingRatio:    "0.5",
				EnableTracing:    true,
				EnableMetrics:    true,
				EnableLogs:       false,
			}
			Expect(k8sClient.Create(ctx, otelEvalHub)).Should(Succeed())
			defer k8sClient.Delete(ctx, otelEvalHub)

			By("Reconciling configmap")
			err := reconciler.reconcileConfigMap(ctx, otelEvalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(otelEvalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())

			By("Checking otel section")
			Expect(config.OTEL).NotTo(BeNil())
			Expect(config.OTEL.Enabled).To(BeTrue())
			Expect(config.OTEL.ExporterType).To(Equal("otlp-grpc"))
			Expect(config.OTEL.ExporterEndpoint).To(Equal("otel-collector:4317"))
			Expect(config.OTEL.ExporterInsecure).To(BeTrue())
			Expect(config.OTEL.SamplingRatio).NotTo(BeNil())
			Expect(*config.OTEL.SamplingRatio).To(Equal(0.5))
			Expect(config.OTEL.EnableTracing).To(BeTrue())
			Expect(config.OTEL.EnableMetrics).To(BeTrue())
			Expect(config.OTEL.EnableLogs).To(BeFalse())
		})

		It("should omit otel section when not configured", func() {
			By("Reconciling configmap for standard EvalHub (no OTEL)")
			err := reconciler.reconcileConfigMap(ctx, evalHub)
			Expect(err).NotTo(HaveOccurred())

			By("Getting configmap")
			configMap := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      evalHubConfigMapName(evalHub),
				Namespace: testNamespace,
			}, configMap)
			Expect(err).NotTo(HaveOccurred())

			By("Parsing config.yaml")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configMap.Data["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())

			By("Checking otel section is absent")
			Expect(config.OTEL).To(BeNil())
		})
	})

	Context("Configuration data generation", func() {
		It("should generate valid configuration data", func() {
			By("Generating configuration data")
			configData, err := reconciler.generateConfigData(ctx, evalHub, nil)
			Expect(err).NotTo(HaveOccurred())

			By("Checking required keys are present")
			Expect(configData).To(HaveKey("config.yaml"))

			By("Validating config.yaml content")
			var config EvalHubConfig
			err = yaml.Unmarshal([]byte(configData["config.yaml"]), &config)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
