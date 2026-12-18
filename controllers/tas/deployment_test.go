package tas

import (
	"context"
	"encoding/json"
	"fmt"
	templateParser "github.com/trustyai-explainability/trustyai-service-operator/controllers/tas/templates"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	trustyaiopendatahubiov1 "github.com/trustyai-explainability/trustyai-service-operator/api/tas/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	//+kubebuilder:scaffold:imports
)

func printKubeObject(obj interface{}) {
	bytes, err := json.MarshalIndent(obj, "", "    ")
	if err != nil {
		fmt.Println("Error printing object:", err)
	} else {
		fmt.Println(string(bytes))
	}
}

func setupAndTestDeploymentDefault(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string) {
	Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
	Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
	Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
	Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())

	deployment := &appsv1.Deployment{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, deployment)
	Expect(err).ToNot(HaveOccurred())
	Expect(deployment).ToNot(BeNil())

	Expect(*deployment.Spec.Replicas).Should(Equal(int32(1)))
	Expect(deployment.Namespace).Should(Equal(namespace))
	Expect(deployment.Name).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/name"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/instance"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(deployment.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

	Expect(len(deployment.Spec.Template.Spec.Containers)).Should(Equal(3))
	Expect(deployment.Spec.Template.Spec.Containers[0].Image).Should(Equal(testTrustAIServiceImage))
	Expect(deployment.Spec.Template.Spec.Containers[1].Image).Should(Equal(testKubeRBACProxyImage))

	WaitFor(func() error {
		internalServiceConfig := getServiceConfig(instance.Name, instance)
		return utils.ReconcileService(ctx, reconciler.Client, instance, internalServiceConfig, serviceTemplatePath, templateParser.ParseResource)
	}, "failed to create service")

	service := &corev1.Service{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: defaultServiceName, Namespace: namespace}, service)
	}, "failed to get Service")

	Expect(service.Annotations["prometheus.io/path"]).Should(Equal("/q/metrics"))
	Expect(service.Annotations["prometheus.io/scheme"]).Should(Equal("http"))
	Expect(service.Annotations["prometheus.io/scrape"]).Should(Equal("true"))
	Expect(service.Namespace).Should(Equal(namespace))

	WaitFor(func() error {
		err := reconciler.createServiceAccount(ctx, instance)
		return err
	}, "failed to create service account")

	// Verify service account was created for RBAC proxy
	serviceAccountName := generateServiceAccountName(instance)
	serviceAccount := &corev1.ServiceAccount{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: serviceAccountName, Namespace: namespace}, serviceAccount)
	}, "failed to get Service Account")

	// Check if the service account has the expected labels
	Expect(serviceAccount.Labels["app"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/instance"]).Should(Equal(instance.Name))
	Expect(serviceAccount.Labels["app.kubernetes.io/name"]).Should(Equal(serviceAccountName))
	Expect(serviceAccount.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

}

func setupAndTestDeploymentConfigMap(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string) {
	serviceImage := "custom-service-image:foo"
	kubeRBACProxyImage := "custom-kube-rbac-proxy:bar"
	Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())

	WaitFor(func() error {
		configMap := createConfigMap(operatorNamespace, kubeRBACProxyImage, serviceImage)
		return k8sClient.Create(ctx, configMap)
	}, "failed to create ConfigMap")

	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
	Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
	WaitFor(func() error {
		return reconciler.ensureDeployment(ctx, instance, caBundle, false)
	}, "failed to reconcile deployment")

	deployment := &appsv1.Deployment{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: namespace}, deployment)
	}, "failed to get updated deployment")
	Expect(deployment).ToNot(BeNil())

	Expect(*deployment.Spec.Replicas).Should(Equal(int32(1)))
	Expect(deployment.Namespace).Should(Equal(namespace))
	Expect(deployment.Name).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/name"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/instance"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(deployment.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

	Expect(len(deployment.Spec.Template.Spec.Containers)).Should(Equal(3))
	Expect(deployment.Spec.Template.Spec.Containers[0].Image).Should(Equal(serviceImage))
	Expect(deployment.Spec.Template.Spec.Containers[1].Image).Should(Equal(kubeRBACProxyImage))

	WaitFor(func() error {
		internalServiceConfig := getServiceConfig(instance.Name, instance)
		return utils.ReconcileService(ctx, reconciler.Client, instance, internalServiceConfig, serviceTemplatePath, templateParser.ParseResource)
	}, "failed to create service")

	service := &corev1.Service{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: defaultServiceName, Namespace: namespace}, service)
	}, "failed to get Service")

	Expect(service.Annotations["prometheus.io/path"]).Should(Equal("/q/metrics"))
	Expect(service.Annotations["prometheus.io/scheme"]).Should(Equal("http"))
	Expect(service.Annotations["prometheus.io/scrape"]).Should(Equal("true"))
	Expect(service.Namespace).Should(Equal(namespace))

	WaitFor(func() error {
		err := reconciler.createServiceAccount(ctx, instance)
		return err
	}, "failed to create service account")

	// Verify service account was created for RBAC proxy
	serviceAccountName := generateServiceAccountName(instance)
	serviceAccount := &corev1.ServiceAccount{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: serviceAccountName, Namespace: namespace}, serviceAccount)
	}, "failed to get Service Account")

	// Check if the service account has the expected labels
	Expect(serviceAccount.Labels["app"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/instance"]).Should(Equal(instance.Name))
	Expect(serviceAccount.Labels["app.kubernetes.io/name"]).Should(Equal(serviceAccountName))
	Expect(serviceAccount.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

}

func setupAndTestDeploymentNoCustomCABundle(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string) {
	Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
	Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())

	if instance.IsMigration() {
		Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai"))).To(Succeed())
	}

	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
	Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
	WaitFor(func() error {
		return reconciler.ensureDeployment(ctx, instance, caBundle, false)
	}, "failed to create deployment")

	deployment := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
	Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

	Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(instance.Name + "-proxy"))

	customCertificatesBundleVolumeName := caBundle
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		Expect(volume.Name).ToNot(Equal(customCertificatesBundleVolumeName))
	}

	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, volumeMount := range container.VolumeMounts {
			Expect(volumeMount.Name).ToNot(Equal(customCertificatesBundleVolumeName))
		}
		for _, arg := range container.Args {
			Expect(arg).ToNot(ContainSubstring("--openshift-ca"))
		}
	}

}

func setupAndTestDeploymentCustomCABundle(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string) {
	caBundleConfigMap := createTrustedCABundleConfigMap(namespace)
	Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
	Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
	Expect(k8sClient.Create(ctx, caBundleConfigMap)).To(Succeed())

	if instance.IsMigration() {
		Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai"))).To(Succeed())
	}

	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
	Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
	WaitFor(func() error {
		return reconciler.ensureDeployment(ctx, instance, caBundle, false)
	}, "failed to create deployment")

	deployment := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
	Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

	Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(instance.Name + "-proxy"))

	foundCustomCertificatesBundleVolumeMount := false

	customCertificatesBundleMountPath := "/etc/ssl/certs/ca-bundle.crt"
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, volumeMount := range container.VolumeMounts {
			if volumeMount.Name == caBundleName && volumeMount.MountPath == customCertificatesBundleMountPath {
				foundCustomCertificatesBundleVolumeMount = true
			}
		}
	}
	Expect(foundCustomCertificatesBundleVolumeMount).To(BeTrue(), caBundleName+" volume mount not found in any container")

	Expect(k8sClient.Delete(ctx, caBundleConfigMap)).To(Succeed(), "failed to delete custom certificates bundle ConfigMap")

}

func setupAndTestDeploymentServiceAccount(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string, mode string) {
	Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
	Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())

	if instance.IsMigration() {
		Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai"))).To(Succeed())
	}

	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	if mode == "PVC" {
		Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
	}
	Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
	WaitFor(func() error {
		return reconciler.ensureDeployment(ctx, instance, caBundle, false)
	}, "failed to create deployment")

	deployment := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
	Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

	Expect(deployment.Spec.Template.Spec.ServiceAccountName).To(Equal(instance.Name + "-proxy"))
}

func setupAndTestDeploymentInferenceService(instance *trustyaiopendatahubiov1.TrustyAIService, namespace string, mode string) {
	WaitFor(func() error {
		return createNamespace(ctx, k8sClient, namespace)
	}, "failed to create namespace")
	cmErr := k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))
	if cmErr != nil {
		Expect(apierrors.IsAlreadyExists(cmErr)).To(BeTrue(), "unexpected error creating operator ConfigMap: %v", cmErr)
	}

	if instance.IsMigration() {
		Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai"))).To(Succeed())
	}

	caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

	WaitFor(func() error {
		return createTestPVC(ctx, k8sClient, instance)
	}, "failed to create PVC")
	WaitFor(func() error {
		return reconciler.ensureDeployment(ctx, instance, caBundle, false)
	}, "failed to create deployment")

	// Creating the InferenceService where the reconciler reads it. Serving goes
	// through the dynamic client against the envtest API server, so a fixture
	// created on the fake client below was invisible to the operator: the specs
	// that name this helper asserted nothing about InferenceService linkage once
	// the direct patchKServe assertion went away.
	envtestClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	WaitFor(func() error {
		return createNamespace(ctx, envtestClient, namespace)
	}, "failed to create the namespace in the API server")

	servingResource := servingDynamic.Resource(testServingContract().gvr).Namespace(namespace)
	inferenceService := createInferenceService("my-model", namespace)
	// RawDeployment is the mode whose sink is written with the https URL; without
	// a mode the object is skipped as unknown, which is how this fixture could
	// look configured while nothing happened.
	inferenceService.SetAnnotations(map[string]string{deploymentModeAnnotation: DEPLOYMENT_MODE_RAW})
	WaitFor(func() error {
		_, createErr := servingResource.Create(ctx, inferenceService, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}, "failed to create InferenceService")
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(servingResource.Delete(ctx, "my-model", metav1.DeleteOptions{}))).To(Succeed())
	})

	deployment := &appsv1.Deployment{}
	WaitFor(func() error {
		// Define defaultServiceName for the deployment created by the operator
		namespacedNamed := types.NamespacedName{
			Namespace: namespace,
			Name:      instance.Name,
		}
		return k8sClient.Get(ctx, namespacedNamed, deployment)
	}, "failed to get Deployment")

	Expect(*deployment.Spec.Replicas).Should(Equal(int32(1)))
	Expect(deployment.Namespace).Should(Equal(namespace))
	Expect(deployment.Name).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/name"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/instance"]).Should(Equal(defaultServiceName))
	Expect(deployment.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(deployment.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

	WaitFor(func() error {
		err := reconciler.createServiceAccount(ctx, instance)
		return err
	}, "failed to create service account")

	// Verify service account was created for RBAC proxy
	serviceAccountName := generateServiceAccountName(instance)
	serviceAccount := &corev1.ServiceAccount{}
	WaitFor(func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Name: serviceAccountName, Namespace: namespace}, serviceAccount)
	}, "failed to get Service Account")

	// Check if the service account has the expected labels
	Expect(serviceAccount.Labels["app"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/instance"]).Should(Equal(instance.Name))
	Expect(serviceAccount.Labels["app.kubernetes.io/name"]).Should(Equal(serviceAccountName))
	Expect(serviceAccount.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
	Expect(serviceAccount.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

	// Drive the write path a reconcile would drive, and assert the linkage this
	// spec is named for. The reconciler under test reads serving through the
	// dynamic client, so the serving work runs on a reconciler backed by the API
	// server while the rest of the assertions stay on the fake client.
	servingReconciler := &TrustyAIServiceReconciler{
		Client:        envtestClient,
		APIReader:     envtestClient,
		Dynamic:       servingDynamic,
		Scheme:        scheme.Scheme,
		EventRecorder: recorder,
		Namespace:     operatorNamespace,
	}

	report := servingReconciler.inferenceServicesReport(ctx, namespace)
	Expect(report.err).NotTo(HaveOccurred())
	Expect(report.contract.state).To(Equal(servingStateUsable))
	Expect(report.present).To(BeTrue(), "the reconciler cannot see the InferenceService fixture")

	shouldContinue, handleErr := servingReconciler.handleInferenceServices(ctx, instance, report, namespace, modelMeshLabelKey, modelMeshLabelValue, payloadProcessorName, instance.Name, false)
	Expect(handleErr).NotTo(HaveOccurred())
	Expect(shouldContinue).To(BeTrue())

	patched, err := servingResource.Get(ctx, "my-model", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	logger, found, err := unstructured.NestedMap(patched.Object, predictorLoggerFieldPathParts...)
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue(), "payload capture was not written to the InferenceService")
	Expect(servingLoggerURLOf(logger)).To(Equal(utils.GenerateHTTPSKServeLoggerURL(instance.Name, namespace)),
		"the InferenceService was not linked to this TrustyAIService instance")

}

var _ = Describe("TrustyAI operator", func() {

	BeforeEach(func() {
		recorder = record.NewFakeRecorder(10)
		k8sClient = fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		reconciler = &TrustyAIServiceReconciler{
			Client:        k8sClient,
			Dynamic:       servingDynamic,
			Scheme:        scheme.Scheme,
			EventRecorder: recorder,
			Namespace:     operatorNamespace,
		}
		ctx = context.Background()
	})

	AfterEach(func() {
		// Attempt to delete the ConfigMap
		configMap := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, types.NamespacedName{
			Namespace: operatorNamespace,
			Name:      imageConfigMap,
		}, configMap)

		// If the ConfigMap exists, delete it
		if err == nil {
			Expect(k8sClient.Delete(ctx, configMap)).To(Succeed())
		} else if !apierrors.IsNotFound(err) {
			Fail(fmt.Sprintf("Unexpected error while getting ConfigMap: %s", err))
		}
	})

	Context("When deploying with default settings without an InferenceService", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService
		It("Creates a deployment and a service with the default configuration in PVC-mode", func() {
			namespace := "trusty-ns-a-1-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentDefault(instance, namespace)
		})
		It("Creates a deployment and a service with the default configuration in DB-mode (mysql)", func() {
			namespace := "trusty-ns-a-1-db"
			instance = createDefaultDBCustomResource(namespace)
			WaitFor(func() error {
				secret := createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mysql", "trustyai_service")
				return k8sClient.Create(ctx, secret)
			}, "failed to create ConfigMap")
			setupAndTestDeploymentDefault(instance, namespace)
		})
		It("Creates a deployment and a service with the default configuration in DB-mode (mariadb)", func() {
			namespace := "trusty-ns-a-1-db"
			instance = createDefaultDBCustomResource(namespace)
			WaitFor(func() error {
				secret := createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai_service")
				return k8sClient.Create(ctx, secret)
			}, "failed to create ConfigMap")
			setupAndTestDeploymentDefault(instance, namespace)
		})

	})

	Context("When deploying with a ConfigMap and without an InferenceService", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService

		It("Creates a deployment and a service with the ConfigMap configuration in PVC-mode", func() {
			namespace := "trusty-ns-a-1-cm-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentConfigMap(instance, namespace)
		})
		It("Creates a deployment and a service with the ConfigMap configuration in DB-mode", func() {
			namespace := "trusty-ns-a-1-cm-db"
			instance = createDefaultDBCustomResource(namespace)
			setupAndTestDeploymentConfigMap(instance, namespace)
		})

	})

	Context("When deploying with default settings without an InferenceService", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService

		It("should set environment variables correctly in PVC mode", func() {

			namespace := "trusty-ns-a-4-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			//printKubeObject(instance)
			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())

			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

			Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())

			deployment := &appsv1.Deployment{}
			namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
			Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

			//printKubeObject(deployment)

			foundEnvVar := func(envVars []corev1.EnvVar, name string) *corev1.EnvVar {
				for _, env := range envVars {
					if env.Name == name {
						return &env
					}
				}
				return nil
			}

			var trustyaiServiceContainer *corev1.Container
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "trustyai-service" {
					trustyaiServiceContainer = &container
					break
				}
			}

			Expect(trustyaiServiceContainer).NotTo(BeNil(), "trustyai-service container not found")

			// Checking the environment variables of the trustyai-service container
			var envVar *corev1.EnvVar

			//envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_BATCH_SIZE")
			//Expect(envVar).NotTo(BeNil(), "Env var SERVICE_BATCH_SIZE not found")
			//Expect(envVar.Value).To(Equal("5000"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FILENAME")
			Expect(envVar).NotTo(BeNil(), "Env var STORAGE_DATA_FILENAME not found")
			Expect(envVar.Value).To(Equal("data.csv"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_STORAGE_FORMAT")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_STORAGE_FORMAT not found")
			Expect(envVar.Value).To(Equal("PVC"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FOLDER")
			Expect(envVar).NotTo(BeNil(), "Env var STORAGE_DATA_FOLDER not found")
			Expect(envVar.Value).To(Equal("/data"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_DATA_FORMAT")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_DATA_FORMAT not found")
			Expect(envVar.Value).To(Equal("CSV"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_METRICS_SCHEDULE")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_METRICS_SCHEDULE not found")
			Expect(envVar.Value).To(Equal("5s"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_HIBERNATE_ORM_ACTIVE")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_HIBERNATE_ORM_ACTIVE not found")
			Expect(envVar.Value).To(Equal("false"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_DB_KIND")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_MAX_SIZE")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_USERNAME")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_PASSWORD")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_SERVICE")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_PORT")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_URL")
			Expect(envVar).To(BeNil())

		})

		DescribeTable("should set environment variables correctly in DB mode", func(kind string) {

			namespace := "trusty-ns-a-4-db"
			instance = createDefaultDBCustomResource(namespace)
			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, kind, "trustyai"))).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

			Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())

			deployment := &appsv1.Deployment{}
			namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
			Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

			foundEnvVar := func(envVars []corev1.EnvVar, name string) *corev1.EnvVar {
				for _, env := range envVars {
					if env.Name == name {
						return &env
					}
				}
				return nil
			}

			var trustyaiServiceContainer *corev1.Container
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "trustyai-service" {
					trustyaiServiceContainer = &container
					break
				}
			}

			Expect(trustyaiServiceContainer).NotTo(BeNil(), "trustyai-service container not found")
			Expect(trustyaiServiceContainer.StartupProbe).To(BeNil())
			Expect(deployment.Spec.ProgressDeadlineSeconds).To(BeNil())

			// Checking the environment variables of the trustyai-service container
			var envVar *corev1.EnvVar

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FILENAME")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_STORAGE_FORMAT")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_STORAGE_FORMAT not found")
			Expect(envVar.Value).To(Equal(STORAGE_DATABASE))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FOLDER")
			Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, migrationEnvVarName)
			Expect(envVar).To(BeNil())

			//envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_DATA_FORMAT")
			//Expect(envVar).To(BeNil())

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_METRICS_SCHEDULE")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_METRICS_SCHEDULE not found")
			Expect(envVar.Value).To(Equal("5s"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_HIBERNATE_ORM_ACTIVE")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_HIBERNATE_ORM_ACTIVE not found")
			Expect(envVar.Value).To(Equal("true"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_DB_KIND")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseKind"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_MAX_SIZE")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_JDBC_MAX_SIZE not found")
			Expect(envVar.Value).To(Equal("16"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_USERNAME")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseUsername"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_PASSWORD")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databasePassword"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_SERVICE")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_SERVICE not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_SERVICE does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_SERVICE is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseService"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_PORT")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_PORT not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_PORT does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_PORT is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databasePort"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_NAME")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_NAME not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_NAME does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_NAME is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseName"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_URL")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_JDBC_URL not found")
			Expect(envVar.Value).To(Equal("jdbc:${QUARKUS_DATASOURCE_DB_KIND}://${DATABASE_SERVICE}:${DATABASE_PORT}/${DATABASE_NAME}"))

		},
			Entry("MariaDB", "mariadb"),
			Entry("PostgreSQL", "postgresql"),
			Entry("SQLite", "sqlite"),
		)

		It("should set environment variables correctly in migration mode", func() {

			namespace := "trusty-ns-a-4-migration"
			instance = createDefaultMigrationCustomResource(namespace)
			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
			Expect(k8sClient.Create(ctx, createDatabaseConfiguration(namespace, defaultDatabaseConfigurationName, "mariadb", "trustyai"))).To(Succeed())
			//printKubeObject(instance)
			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

			Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())

			deployment := &appsv1.Deployment{}
			namespacedName := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
			Expect(k8sClient.Get(ctx, namespacedName, deployment)).Should(Succeed())

			foundEnvVar := func(envVars []corev1.EnvVar, name string) *corev1.EnvVar {
				for _, env := range envVars {
					if env.Name == name {
						return &env
					}
				}
				return nil
			}

			var trustyaiServiceContainer *corev1.Container
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "trustyai-service" {
					trustyaiServiceContainer = &container
					break
				}
			}

			Expect(trustyaiServiceContainer).NotTo(BeNil(), "trustyai-service container not found")
			Expect(trustyaiServiceContainer.StartupProbe).NotTo(BeNil())
			Expect(trustyaiServiceContainer.StartupProbe.HTTPGet).To(Equal(trustyaiServiceContainer.LivenessProbe.HTTPGet))
			Expect(trustyaiServiceContainer.StartupProbe.FailureThreshold * trustyaiServiceContainer.StartupProbe.PeriodSeconds).To(Equal(int32(1800)))
			Expect(deployment.Spec.ProgressDeadlineSeconds).NotTo(BeNil())
			Expect(*deployment.Spec.ProgressDeadlineSeconds).To(BeNumerically(">", 1800))

			// Checking the environment variables of the trustyai-service container
			var envVar *corev1.EnvVar

			//envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_BATCH_SIZE")
			//Expect(envVar).To(BeNil(), "Env var SERVICE_BATCH_SIZE not found")
			//Expect(envVar.Value).To(Equal("5000"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FILENAME")
			Expect(envVar).ToNot(BeNil())
			Expect(envVar.Value).To(Equal("data.csv"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_STORAGE_FORMAT")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_STORAGE_FORMAT not found")
			Expect(envVar.Value).To(Equal(STORAGE_DATABASE))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_ATTEMPT_MIGRATION")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_ATTEMPT_MIGRATION not found")
			Expect(envVar.Value).To(Equal("true"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "STORAGE_DATA_FOLDER")
			Expect(envVar).ToNot(BeNil())
			Expect(envVar.Value).To(Equal("/data"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_DATA_FORMAT")
			Expect(envVar).ToNot(BeNil())
			Expect(envVar.Value).To(Equal("CSV"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, migrationEnvVarName)
			Expect(envVar).ToNot(BeNil(), "Env var "+migrationEnvVarName+" not found")
			Expect(envVar.Value).To(Equal("true"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "SERVICE_METRICS_SCHEDULE")
			Expect(envVar).NotTo(BeNil(), "Env var SERVICE_METRICS_SCHEDULE not found")
			Expect(envVar.Value).To(Equal("5s"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_HIBERNATE_ORM_ACTIVE")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_HIBERNATE_ORM_ACTIVE not found")
			Expect(envVar.Value).To(Equal("true"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_DB_KIND")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_DB_KIND is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseKind"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_MAX_SIZE")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_JDBC_MAX_SIZE not found")
			Expect(envVar.Value).To(Equal("16"))

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_USERNAME")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_USERNAME is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseUsername"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_PASSWORD")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_PASSWORD is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databasePassword"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_SERVICE")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_SERVICE not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_SERVICE does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_SERVICE is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseService"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_PORT")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_PORT not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_PORT does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_PORT is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databasePort"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "DATABASE_NAME")
			Expect(envVar).NotTo(BeNil(), "Env var DATABASE_NAME not found")
			Expect(envVar.ValueFrom).NotTo(BeNil(), "Env var DATABASE_NAME does not have ValueFrom set")
			Expect(envVar.ValueFrom.SecretKeyRef).NotTo(BeNil(), "Env var DATABASE_NAME is not using SecretKeyRef")
			Expect(envVar.ValueFrom.SecretKeyRef.Name).To(Equal(defaultDatabaseConfigurationName), "Secret name does not match")
			Expect(envVar.ValueFrom.SecretKeyRef.Key).To(Equal("databaseName"), "Secret key does not match")

			envVar = foundEnvVar(trustyaiServiceContainer.Env, "QUARKUS_DATASOURCE_JDBC_URL")
			Expect(envVar).NotTo(BeNil(), "Env var QUARKUS_DATASOURCE_JDBC_URL not found")
			Expect(envVar.Value).To(Equal("jdbc:${QUARKUS_DATASOURCE_DB_KIND}://${DATABASE_SERVICE}:${DATABASE_PORT}/${DATABASE_NAME}"))

		})

	})

	Context("When the existing Deployment has a stale immutable selector", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService
		It("deletes and recreates the Deployment instead of failing to update it", func() {
			namespace := "trusty-ns-a-5-stale-selector"
			instance = createDefaultPVCCustomResource(namespace)

			// Intercept Delete/Update calls for the Deployment to prove the code
			// takes the delete+recreate path rather than attempting a plain Update
			// (which a real API server would reject for an immutable field change).
			var deploymentDeleted, deploymentUpdated bool
			trackingClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deploymentDeleted = true
					}
					return c.Delete(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deploymentUpdated = true
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			k8sClient = trackingClient
			reconciler = &TrustyAIServiceReconciler{
				Client:        trackingClient,
				Dynamic:       servingDynamic,
				Scheme:        scheme.Scheme,
				EventRecorder: recorder,
				Namespace:     operatorNamespace,
			}

			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

			Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())

			// Simulate a Deployment left over from an older operator version with a
			// different (now stale) selector, as if the label convention changed
			// across an upgrade.
			desired, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			stale := desired.DeepCopy()
			stale.Spec.Selector.MatchLabels["app"] = "stale-value"
			stale.Spec.Template.Labels["app"] = "stale-value"
			Expect(ctrl.SetControllerReference(instance, stale, reconciler.Scheme)).To(Succeed())
			Expect(k8sClient.Create(ctx, stale)).To(Succeed())

			Expect(reconciler.updateDeployment(ctx, instance, testTrustAIServiceImage, caBundle)).To(Succeed())

			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, deployment)).To(Succeed())

			Expect(deployment.Spec.Selector.MatchLabels["app"]).To(Equal(instance.Name), "selector should match the current desired value, not the stale one")
			Expect(deploymentDeleted).To(BeTrue(), "stale Deployment should have been deleted")
			Expect(deploymentUpdated).To(BeFalse(), "Deployment should not be updated in place when the selector changed")
		})
	})

	Context("When an existing Deployment was rendered by a previous operator release", func() {
		const oldServiceImage = "registry.example.com/odh-trustyai-service-rhel9@sha256:java35"
		const oldProxyImage = "registry.example.com/odh-kube-rbac-proxy-rhel9@sha256:oldproxy"

		type counters struct{ updates, patches, deletes int }

		setup := func(namespace string, instance *trustyaiopendatahubiov1.TrustyAIService) (*counters, CustomCertificatesBundle) {
			count := &counters{}
			trackingClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(&appsv1.Deployment{}).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						count.updates++
					}
					return c.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						count.patches++
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						count.deletes++
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			k8sClient = trackingClient
			reconciler = &TrustyAIServiceReconciler{
				Client:        trackingClient,
				Scheme:        scheme.Scheme,
				EventRecorder: recorder,
				Namespace:     operatorNamespace,
			}
			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)
			if !instance.Spec.Storage.IsDatabaseConfigurationsSet() {
				Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			}
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())
			return count, caBundle
		}

		// release35 shapes a current render like a Deployment written by the 3.5
		// operator: Java and proxy images from the old release, no internal TLS
		// proxy, old proxy flags, no TLS/port env, the native serving-key mount,
		// and no record of the images it was rendered from.
		release35 := func(instance *trustyaiopendatahubiov1.TrustyAIService, caBundle CustomCertificatesBundle) *appsv1.Deployment {
			d, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			delete(d.Annotations, renderedImagesAnnotation)
			var containers []corev1.Container
			for _, c := range d.Spec.Template.Spec.Containers {
				switch c.Name {
				case "trustyai-service":
					c.Image = oldServiceImage
					var env []corev1.EnvVar
					for _, e := range c.Env {
						if !ownedAppEnvNames[e.Name] {
							env = append(env, e)
						}
					}
					c.Env = env
					// 3.5 mounted the internal serving key; keep a single mount
					// (createDeploymentObject may already include it).
					hasInternalMount := false
					for _, m := range c.VolumeMounts {
						if m.Name == instance.Name+"-internal" || m.MountPath == "/etc/tls/internal" {
							hasInternalMount = true
							break
						}
					}
					if !hasInternalMount {
						c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: instance.Name + "-internal", MountPath: "/etc/tls/internal"})
					}
					containers = append(containers, c)
				case KubeRBACProxyName:
					c.Image = oldProxyImage
					c.Args = []string{"--secure-listen-address=0.0.0.0:8443", "--upstream=http://127.0.0.1:8080/", "--tls-min-version=VersionTLS12"}
					containers = append(containers, c)
				}
			}
			d.Spec.Template.Spec.Containers = containers
			return d
		}

		images := func(d *appsv1.Deployment) map[string]string {
			m := map[string]string{}
			for _, c := range d.Spec.Template.Spec.Containers {
				m[c.Name] = c.Image
			}
			return m
		}

		get := func(instance *trustyaiopendatahubiov1.TrustyAIService) *appsv1.Deployment {
			d := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, d)).To(Succeed())
			return d
		}

		expectCurrentTopology := func(d *appsv1.Deployment, instance *trustyaiopendatahubiov1.TrustyAIService) {
			got := images(d)
			Expect(got["trustyai-service"]).To(Equal(testTrustAIServiceImage))
			Expect(got[KubeRBACProxyName]).To(Equal(testKubeRBACProxyImage))
			Expect(got["internal-tls-proxy"]).To(Equal(testKubeRBACProxyImage))
			Expect(d.Annotations[renderedImagesAnnotation]).To(Equal(renderedImages(testTrustAIServiceImage, testKubeRBACProxyImage)))
			app := serviceContainer(d)
			env := map[string]string{}
			for _, e := range app.Env {
				env[e.Name] = e.Value
			}
			Expect(env).To(HaveKey("TLS_POLICY"))
			Expect(env).To(HaveKeyWithValue("HTTP_PORT", "8081"))
			Expect(env).To(HaveKeyWithValue("HEALTH_PORT", "8080"))
			Expect(env).NotTo(HaveKey("SSL_PORT"))
			Expect(env).To(HaveKeyWithValue("TLS_CERT_FILE", "/var/run/trustyai/no-native-tls/tls.crt"))
			Expect(env).To(HaveKeyWithValue("TLS_KEY_FILE", "/var/run/trustyai/no-native-tls/tls.key"))
			for _, m := range app.VolumeMounts {
				Expect(m.MountPath).ToNot(Equal("/etc/tls/internal"), "native serving-key mount must be gone")
			}
			Expect(app.ReadinessProbe).ToNot(BeNil())
			Expect(app.ReadinessProbe.HTTPGet).ToNot(BeNil())
			Expect(app.ReadinessProbe.HTTPGet.Port.IntVal).To(Equal(int32(8080)))
			Expect(app.ReadinessProbe.HTTPGet.Path).To(Equal("/q/health/ready"))
		}

		It("converges a 3.5 Deployment to the resolved images and topology, then stays stable", func() {
			instance := createDefaultPVCCustomResource("trusty-ns-a-6-upgrade-35")
			count, caBundle := setup(instance.Namespace, instance)
			legacy := release35(instance, caBundle)
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
			Expect(images(get(instance))["trustyai-service"]).To(Equal(oldServiceImage))

			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			expectCurrentTopology(get(instance), instance)
			Expect(count.updates).To(BeNumerically(">=", 1))
			Expect(count.deletes).To(BeZero(), "the Deployment must be updated in place, not recreated")

			settled := *count
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			Expect(*count).To(Equal(settled), "a second reconcile must not touch the Deployment")
		})

		It("converges a Deployment already broken by the TLS-only patch on the old images", func() {
			instance := createDefaultPVCCustomResource("trusty-ns-a-6-upgrade-broken")
			count, caBundle := setup(instance.Namespace, instance)
			legacy := release35(instance, caBundle)
			desired, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			Expect(applyTASTLSDeployment(legacy, desired, false)).To(Succeed())
			Expect(images(legacy)["trustyai-service"]).To(Equal(oldServiceImage), "the TLS patch keeps the old image")
			Expect(k8sClient.Create(ctx, legacy)).To(Succeed())

			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			expectCurrentTopology(get(instance), instance)

			settled := *count
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			Expect(*count).To(Equal(settled))
		})

		It("re-renders when only the proxy image changed", func() {
			instance := createDefaultPVCCustomResource("trusty-ns-a-6-upgrade-proxy")
			_, caBundle := setup(instance.Namespace, instance)
			current, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			current.Annotations[renderedImagesAnnotation] = renderedImages(testTrustAIServiceImage, oldProxyImage)
			for i := range current.Spec.Template.Spec.Containers {
				if current.Spec.Template.Spec.Containers[i].Name != "trustyai-service" {
					current.Spec.Template.Spec.Containers[i].Image = oldProxyImage
				}
			}
			Expect(k8sClient.Create(ctx, current)).To(Succeed())

			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			expectCurrentTopology(get(instance), instance)
		})

		It("does not touch a Deployment that already matches the resolved images", func() {
			instance := createDefaultPVCCustomResource("trusty-ns-a-6-upgrade-current")
			count, caBundle := setup(instance.Namespace, instance)
			current, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			Expect(k8sClient.Create(ctx, current)).To(Succeed())

			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			Expect(*count).To(Equal(counters{}))
		})

		It("converges a bare-integer SERVICE_METRICS_SCHEDULE without a full re-render", func() {
			instance := createDefaultPVCCustomResource("trusty-ns-a-6-upgrade-metrics")
			count, caBundle := setup(instance.Namespace, instance)
			current, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			app := serviceContainer(current)
			for i := range app.Env {
				if app.Env[i].Name == "SERVICE_METRICS_SCHEDULE" {
					// Leftover from the incorrect integer-only conversion.
					app.Env[i].Value = "5"
					break
				}
			}
			Expect(k8sClient.Create(ctx, current)).To(Succeed())

			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())

			Expect(count.updates).To(BeZero(), "matching images must not trigger a full re-render")
			Expect(count.patches).To(BeNumerically(">=", 1))
			got := ""
			for _, env := range serviceContainer(get(instance)).Env {
				if env.Name == "SERVICE_METRICS_SCHEDULE" {
					got = env.Value
					break
				}
			}
			Expect(got).To(Equal("5s"))

			settled := *count
			Expect(reconciler.ensureDeployment(ctx, instance, caBundle, false)).To(Succeed())
			Expect(*count).To(Equal(settled), "already-normalized schedule must not churn")
		})

		Context("and the CR stops requesting migration", func() {
			prepare := func(namespace string) (*trustyaiopendatahubiov1.TrustyAIService, *counters, CustomCertificatesBundle) {
				migrating := createDefaultMigrationCustomResource(namespace)
				count, caBundle := setup(namespace, migrating)
				running, err := reconciler.createDeploymentObject(ctx, migrating, testTrustAIServiceImage, caBundle)
				Expect(err).ToNot(HaveOccurred())
				Expect(deploymentHasMigration(running)).To(BeTrue())
				Expect(k8sClient.Create(ctx, running)).To(Succeed())

				finished := migrating.DeepCopy()
				finished.Spec.Storage.Folder = ""
				finished.Spec.Data.Filename = ""
				Expect(finished.IsMigration()).To(BeFalse())
				return finished, count, caBundle
			}

			It("keeps the migration settings while the rollout is still in progress", func() {
				finished, count, caBundle := prepare("trusty-ns-a-6-migration-wait")

				Expect(reconciler.ensureDeployment(ctx, finished, caBundle, false)).To(Succeed())

				d := get(finished)
				Expect(deploymentHasMigration(d)).To(BeTrue(), "an unfinished migration must not be restarted")
				Expect(serviceContainer(d).StartupProbe).NotTo(BeNil(), "TLS patch must not clear the migration startup probe")
				Expect(count.updates).To(BeZero())
			})

			It("removes them once the rollout is complete", func() {
				finished, count, caBundle := prepare("trusty-ns-a-6-migration-done")
				ready := get(finished)
				one := int32(1)
				ready.Spec.Replicas = &one
				ready.Status = appsv1.DeploymentStatus{UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
				Expect(k8sClient.Status().Update(ctx, ready)).To(Succeed())
				before := count.updates

				Expect(reconciler.ensureDeployment(ctx, finished, caBundle, false)).To(Succeed())

				Expect(deploymentHasMigration(get(finished))).To(BeFalse())
				Expect(count.updates).To(BeNumerically(">", before))
			})

			It("still converges a stale image even though the rollout never completed", func() {
				finished, _, caBundle := prepare("trusty-ns-a-6-migration-stale")
				stale := get(finished)
				stale.Annotations[renderedImagesAnnotation] = renderedImages(oldServiceImage, oldProxyImage)
				serviceContainer(stale).Image = oldServiceImage
				Expect(k8sClient.Update(ctx, stale)).To(Succeed())

				Expect(reconciler.ensureDeployment(ctx, finished, caBundle, false)).To(Succeed())

				d := get(finished)
				Expect(images(d)["trustyai-service"]).To(Equal(testTrustAIServiceImage))
				Expect(deploymentHasMigration(d)).To(BeFalse(), "a crash-looping old image cannot be mid-migration")
			})
		})
	})

	Context("When a same-named Deployment exists but is not owned by the CR", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService
		It("refuses to delete or update the foreign Deployment", func() {
			namespace := "trusty-ns-a-6-foreign-deployment"
			instance = createDefaultPVCCustomResource(namespace)

			var deploymentDeleted, deploymentUpdated bool
			trackingClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deploymentDeleted = true
					}
					return c.Delete(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*appsv1.Deployment); ok {
						deploymentUpdated = true
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			k8sClient = trackingClient
			reconciler = &TrustyAIServiceReconciler{
				Client:        trackingClient,
				Dynamic:       servingDynamic,
				Scheme:        scheme.Scheme,
				EventRecorder: recorder,
				Namespace:     operatorNamespace,
			}

			Expect(createNamespace(ctx, k8sClient, namespace)).To(Succeed())
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())
			caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

			Expect(createTestPVC(ctx, k8sClient, instance)).To(Succeed())
			Expect(reconciler.createServiceAccount(ctx, instance)).To(Succeed())

			// A Deployment with the same name/namespace the operator would use,
			// but with no OwnerReference back to our CR (e.g. created by a user
			// or another controller before this CR existed).
			foreign, err := reconciler.createDeploymentObject(ctx, instance, testTrustAIServiceImage, caBundle)
			Expect(err).ToNot(HaveOccurred())
			// The construction helper establishes ownership; remove it for this fixture.
			foreign.OwnerReferences = nil
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			Expect(reconciler.updateDeployment(ctx, instance, testTrustAIServiceImage, caBundle)).To(HaveOccurred())

			Expect(deploymentDeleted).To(BeFalse(), "foreign Deployment should not be deleted")
			Expect(deploymentUpdated).To(BeFalse(), "foreign Deployment should not be updated")

			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, deployment)).To(Succeed())
			Expect(deployment.OwnerReferences).To(BeEmpty(), "foreign Deployment should remain unowned")
		})
	})

	Context("When deploying with no custom CA bundle ConfigMap", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService

		It("should use the correct service account and not include CustomCertificatesBundle in PVC-mode", func() {

			namespace := "trusty-ns-a-7-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentNoCustomCABundle(instance, namespace)
		})
		It("should use the correct service account and not include CustomCertificatesBundle in DB-mode", func() {

			namespace := "trusty-ns-a-7-db"
			instance = createDefaultDBCustomResource(namespace)
			setupAndTestDeploymentNoCustomCABundle(instance, namespace)
		})
		It("should use the correct service account and not include CustomCertificatesBundle in migration-mode", func() {

			namespace := "trusty-ns-a-7-migration"
			instance = createDefaultMigrationCustomResource(namespace)
			setupAndTestDeploymentNoCustomCABundle(instance, namespace)
		})

	})

	Context("When deploying with a custom CA bundle ConfigMap", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService

		It("should use the correct service account and include CustomCertificatesBundle in PVC-mode", func() {

			namespace := "trusty-ns-a-8-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentCustomCABundle(instance, namespace)
		})
		It("should use the correct service account and include CustomCertificatesBundle in DB-mode", func() {

			namespace := "trusty-ns-a-8-db"
			instance = createDefaultDBCustomResource(namespace)
			setupAndTestDeploymentCustomCABundle(instance, namespace)
		})
		It("should use the correct service account and include CustomCertificatesBundle in migration-mode", func() {

			namespace := "trusty-ns-a-8-migration"
			instance = createDefaultMigrationCustomResource(namespace)
			setupAndTestDeploymentCustomCABundle(instance, namespace)
		})
	})

	Context("When deploying with default settings without an InferenceService", func() {
		var instance *trustyaiopendatahubiov1.TrustyAIService

		It("should use the correct service account in PVC-mode", func() {

			namespace := "trusty-ns-a-6-pvc"
			instance = createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentServiceAccount(instance, namespace, "PVC")

		})
		It("should use the correct service account in DB-mode", func() {

			namespace := "trusty-ns-a-6-db"
			instance = createDefaultDBCustomResource(namespace)
			setupAndTestDeploymentServiceAccount(instance, namespace, "DATABASE")

		})
		It("should use the correct service account in migration-mode", func() {

			namespace := "trusty-ns-a-6-migration"
			instance = createDefaultMigrationCustomResource(namespace)
			setupAndTestDeploymentServiceAccount(instance, namespace, "DATABASE")

		})
	})

})

var _ = Describe("TrustyAI operator", func() {

	BeforeEach(func() {
		recorder = record.NewFakeRecorder(10)
		reconciler = &TrustyAIServiceReconciler{
			Client:        k8sClient,
			Dynamic:       servingDynamic,
			Scheme:        scheme.Scheme,
			EventRecorder: recorder,
			Namespace:     operatorNamespace,
		}
		ctx = context.Background()
	})

	Context("When deploying with an associated InferenceService", func() {

		It("Sets up the InferenceService and links it to the TrustyAIService deployment in PVC-mode", func() {

			namespace := "trusty-ns-2-pvc"
			instance := createDefaultPVCCustomResource(namespace)
			setupAndTestDeploymentInferenceService(instance, namespace, "PVC")

		})
		It("Sets up the InferenceService and links it to the TrustyAIService deployment in DB-mode", func() {

			namespace := "trusty-ns-2-db"
			instance := createDefaultDBCustomResource(namespace)
			setupAndTestDeploymentInferenceService(instance, namespace, "DATABASE")

		})
		It("Sets up the InferenceService and links it to the TrustyAIService deployment in migration-mode", func() {

			namespace := "trusty-ns-2-migration"
			instance := createDefaultMigrationCustomResource(namespace)
			setupAndTestDeploymentInferenceService(instance, namespace, "DATABASE")

		})

	})
})

var _ = Describe("TrustyAI operator", func() {

	BeforeEach(func() {
		recorder = record.NewFakeRecorder(10)
		k8sClient = fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		reconciler = &TrustyAIServiceReconciler{
			Client:        k8sClient,
			Dynamic:       servingDynamic,
			Scheme:        scheme.Scheme,
			EventRecorder: recorder,
			Namespace:     operatorNamespace,
		}
		ctx = context.Background()
	})

	Context("Across multiple namespaces", func() {
		var instances []*trustyaiopendatahubiov1.TrustyAIService

		var namespaces = []string{"namespace1", "namespace2", "namespace3"}

		instances = make([]*trustyaiopendatahubiov1.TrustyAIService, len(namespaces))

		It("Deploys services with defaults in each specified namespace", func() {
			for i, namespace := range namespaces {
				instances[i] = createDefaultPVCCustomResource(namespace)
				instances[i].Namespace = namespace
				WaitFor(func() error {
					return createNamespace(ctx, k8sClient, namespace)
				}, "failed to create namespace")
			}
			Expect(k8sClient.Create(ctx, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage))).To(Succeed())

			for _, instance := range instances {
				caBundle := reconciler.GetCustomCertificatesBundle(ctx, instance)

				WaitFor(func() error {
					return createTestPVC(ctx, k8sClient, instance)
				}, "failed to create PVC")
				WaitFor(func() error {
					return reconciler.ensureDeployment(ctx, instance, caBundle, false)
				}, "failed to create deployment")
				//Expect(k8sClient.Create(ctx, instance)).Should(Succeed())
				deployment := &appsv1.Deployment{}
				WaitFor(func() error {
					// Define defaultServiceName for the deployment created by the operator
					namespacedNamed := types.NamespacedName{
						Namespace: instance.Namespace,
						Name:      defaultServiceName,
					}
					return k8sClient.Get(ctx, namespacedNamed, deployment)
				}, "failed to get Deployment")

				Expect(*deployment.Spec.Replicas).Should(Equal(int32(1)))
				Expect(deployment.Namespace).Should(Equal(instance.Namespace))
				Expect(deployment.Name).Should(Equal(defaultServiceName))
				Expect(deployment.Labels["app"]).Should(Equal(defaultServiceName))
				Expect(deployment.Labels["app.kubernetes.io/name"]).Should(Equal(defaultServiceName))
				Expect(deployment.Labels["app.kubernetes.io/instance"]).Should(Equal(defaultServiceName))
				Expect(deployment.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
				Expect(deployment.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

				Expect(len(deployment.Spec.Template.Spec.Containers)).Should(Equal(3))
				Expect(deployment.Spec.Template.Spec.Containers[0].Image).Should(Equal(testTrustAIServiceImage))
				Expect(deployment.Spec.Template.Spec.Containers[1].Image).Should(Equal(testKubeRBACProxyImage))

				WaitFor(func() error {
					err := reconciler.createServiceAccount(ctx, instance)
					return err
				}, "failed to create service account")

				// Verify service account was created for RBAC proxy
				serviceAccountName := generateServiceAccountName(instance)
				serviceAccount := &corev1.ServiceAccount{}
				WaitFor(func() error {
					return k8sClient.Get(ctx, types.NamespacedName{Name: serviceAccountName, Namespace: instance.Namespace}, serviceAccount)
				}, "failed to get Service Account")

				// Check if the service account has the expected labels
				Expect(serviceAccount.Labels["app"]).Should(Equal(componentName))
				Expect(serviceAccount.Labels["app.kubernetes.io/instance"]).Should(Equal(instance.Name))
				Expect(serviceAccount.Labels["app.kubernetes.io/name"]).Should(Equal(serviceAccountName))
				Expect(serviceAccount.Labels["app.kubernetes.io/part-of"]).Should(Equal(componentName))
				Expect(serviceAccount.Labels["app.kubernetes.io/version"]).Should(Equal(constants.Version))

			}
		})
	})

})
