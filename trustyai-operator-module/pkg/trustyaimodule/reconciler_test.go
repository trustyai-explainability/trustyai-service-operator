package trustyaimodule

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	common "github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/metadata/annotations"
	platformv1alpha1 "github.com/trustyai-explainability/trustyai-operator-module/pkg/apis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const trustyAIInstanceName = "default-trustyai"

var _ = Describe("TrustyAI Module Reconciler", func() {
	const testNamespace = "default"

	var (
		ctx                = context.Background()
		typeNamespacedName = types.NamespacedName{Name: trustyAIInstanceName}
	)

	newReconciler := func() *TrustyAIModuleReconciler {
		return &TrustyAIModuleReconciler{
			Client:                k8sClient,
			Scheme:                k8sClient.Scheme(),
			Namespace:             testNamespace,
			ManifestsTemplatePath: "../../config/manifests-template",
			EventRecorder:         record.NewFakeRecorder(100),
			SkipDependencyChecks:  true,
		}
	}

	newReconcilerWithDeployer := func() *TrustyAIModuleReconciler {
		r := newReconciler()
		r.Deployer = NewModuleDeployer()
		return r
	}

	managerContainer := func(dep *appsv1.Deployment) *corev1.Container {
		for i := range dep.Spec.Template.Spec.Containers {
			if dep.Spec.Template.Spec.Containers[i].Name == ManagerContainerName {
				return &dep.Spec.Template.Spec.Containers[i]
			}
		}
		return nil
	}

	patchManagerCPULimit := func(dep *appsv1.Deployment, cpu string) {
		container := managerContainer(dep)
		Expect(container).NotTo(BeNil())
		if container.Resources.Limits == nil {
			container.Resources.Limits = corev1.ResourceList{}
		}
		container.Resources.Limits[corev1.ResourceCPU] = resource.MustParse(cpu)
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
	}

	reconcileUntilCurrent := func(r *TrustyAIModuleReconciler) {
		Eventually(func() bool {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			return module.Status.ObservedGeneration == module.Generation
		}, 30*time.Second, 200*time.Millisecond).Should(BeTrue())
	}

	AfterEach(func() {
		module := &platformv1alpha1.TrustyAI{}
		err := k8sClient.Get(ctx, typeNamespacedName, module)
		if err == nil {
			Expect(k8sClient.Delete(ctx, module)).To(Succeed())

			// Drive the finalizer cleanup path so the singleton name is free
			// for the next spec.
			_, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, module))
			}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())
		}
	})

	Context("singleton enforcement", func() {
		It("admits a TrustyAI resource named 'default-trustyai'", func() {
			module := &platformv1alpha1.TrustyAI{
				ObjectMeta: metav1.ObjectMeta{Name: trustyAIInstanceName},
			}
			Expect(k8sClient.Create(ctx, module)).To(Succeed())
		})

		It("rejects a TrustyAI resource not named 'default-trustyai'", func() {
			module := &platformv1alpha1.TrustyAI{
				ObjectMeta: metav1.ObjectMeta{Name: "not-default-trustyai"},
			}
			err := k8sClient.Create(ctx, module)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be named 'default-trustyai'"))
		})
	})

	Context("reconciliation", func() {
		BeforeEach(func() {
			module := &platformv1alpha1.TrustyAI{
				ObjectMeta: metav1.ObjectMeta{Name: trustyAIInstanceName},
			}
			Expect(k8sClient.Create(ctx, module)).To(Succeed())
		})

		It("adds a finalizer on first reconcile", func() {
			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Finalizers).To(ContainElement(FinalizerName))
		})

		It("updates observedGeneration to match metadata.generation after a successful reconcile", func() {
			r := newReconciler()
			// First reconcile only adds the finalizer and requeues.
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.ObservedGeneration).To(Equal(module.Generation))
		})

		It("reports ready when no default service workloads exist", func() {
			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.Phase).To(Equal(common.PhaseReady))

			readyCond := findCondition(module.Status.Conditions, string(common.ConditionTypeReady))
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(readyCond.Reason).To(Equal("AllDependentsHealthy"))

			degradedCond := findCondition(module.Status.Conditions, string(common.ConditionTypeDegraded))
			Expect(degradedCond).NotTo(BeNil())
			Expect(degradedCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(degradedCond.Reason).To(Equal("FullyFunctional"))
		})

		It("reports Ready when the only enabled service has a healthy operand", func() {
			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.EnabledServices = platformv1alpha1.EnabledServices{TAS: true}
			Expect(k8sClient.Update(ctx, module)).To(Succeed())
			Expect(createHealthyTrustyAIService(ctx, k8sClient, testNamespace, "healthy-tas")).To(Succeed())
			DeferCleanup(func() {
				operand := newTrustyAIService(testNamespace, "healthy-tas")
				_ = k8sClient.Delete(ctx, operand)
			})

			r := newReconciler()
			reconcileUntilCurrent(r)

			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.Phase).To(Equal(common.PhaseReady))

			readyCond := findCondition(module.Status.Conditions, string(common.ConditionTypeReady))
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(readyCond.Reason).To(Or(Equal("AllServicesHealthy"), Equal("AllDependentsHealthy")))
		})

		It("reports ready when an explicitly enabled service has no workload", func() {
			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.EnabledServices.TAS = true
			Expect(k8sClient.Update(ctx, module)).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.Phase).To(Equal(common.PhaseReady))
			readyCond := findCondition(module.Status.Conditions, string(common.ConditionTypeReady))
			Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(readyCond.Reason).To(Equal("AllDependentsHealthy"))
			provisioningCond := findCondition(module.Status.Conditions, string(common.ConditionTypeProvisioningSucceeded))
			Expect(provisioningCond.Status).To(Equal(metav1.ConditionTrue))
			degradedCond := findCondition(module.Status.Conditions, string(common.ConditionTypeDegraded))
			Expect(degradedCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(degradedCond.Reason).To(Equal("FullyFunctional"))
		})

		It("records the platform version handshake in status.releases", func() {
			platformCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: PlatformConfigMapName, Namespace: testNamespace},
				Data:       map[string]string{PlatformVersionKey: "3.6.0"},
			}
			Expect(k8sClient.Create(ctx, platformCM)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, platformCM)).To(Succeed())
			})

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.GetPlatformRelease()).To(Equal("3.6.0"))
		})

		It("removes the DSC ConfigMap and finalizer on deletion", func() {
			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: DSCConfigMapName, Namespace: testNamespace}, cm)).To(Succeed())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(k8sClient.Delete(ctx, module)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, module))
			}, 5*time.Second, 100*time.Millisecond).Should(BeTrue())

			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: DSCConfigMapName, Namespace: testNamespace}, cm))).To(BeTrue())
		})

		It("removes cluster-scoped RBAC on deletion", func() {
			clusterRoleName := "trustyai-service-operator-tls-profile-reader"
			clusterRoleBindingName := "trustyai-service-operator-tls-profile-reader-binding"
			cr := &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: clusterRoleName},
				Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			crb := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: clusterRoleBindingName},
				RoleRef: rbacv1.RoleRef{
					APIGroup: "rbac.authorization.k8s.io",
					Kind:     "ClusterRole",
					Name:     clusterRoleName,
				},
				Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "trustyai-service-operator", Namespace: testNamespace}},
			}
			Expect(k8sClient.Create(ctx, crb)).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(k8sClient.Delete(ctx, module)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: clusterRoleName}, cr))).To(BeTrue())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: clusterRoleBindingName}, crb))).To(BeTrue())
		})

		It("removes the DSC ConfigMap and sets Removed status when ManagementState is Removed", func() {
			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: DSCConfigMapName, Namespace: testNamespace}, cm)).To(Succeed())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.ManagementState = common.Removed
			Expect(k8sClient.Update(ctx, module)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: DSCConfigMapName, Namespace: testNamespace}, cm))).To(BeTrue())

			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.Phase).To(Equal(common.PhaseNotReady))
			Expect(module.Status.ObservedGeneration).To(Equal(module.Generation))

			readyCond := findCondition(module.Status.Conditions, string(common.ConditionTypeReady))
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal("ModuleRemoved"))

			degradedCond := findCondition(module.Status.Conditions, string(common.ConditionTypeDegraded))
			Expect(degradedCond).NotTo(BeNil())
			Expect(degradedCond.Status).To(Equal(metav1.ConditionFalse))
		})

		It("reflects enabledServices changes in the deployed operator arguments", func() {
			r := newReconcilerWithDeployer()
			reconcileUntilCurrent(r)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(deploymentEnableServicesArg(dep)).To(Equal("--enable-services=TAS,LMES,EVALHUB,NEMO_GUARDRAILS"))

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.EnabledServices = platformv1alpha1.EnabledServices{TAS: true, LMES: true}
			Expect(k8sClient.Update(ctx, module)).To(Succeed())

			reconcileUntilCurrent(r)

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(deploymentEnableServicesArg(dep)).To(Equal("--enable-services=TAS,LMES"))
		})

		It("deploys only NeMo Guardrails in MCP mode", func() {
			r := newReconcilerWithDeployer()
			reconcileUntilCurrent(r)

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.MCPGuardrailsMode = true
			Expect(k8sClient.Update(ctx, module)).To(Succeed())

			reconcileUntilCurrent(r)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(deploymentEnableServicesArg(dep)).To(Equal("--enable-services=NEMO_GUARDRAILS"))
		})

		It("preserves user CPU limits on the service operator Deployment when unmanaged", func() {
			// Regression for RHOAIENG-101065 / ODS-2664: without
			// opendatahub.io/managed=true, reconcile must keep allowlisted
			// resource fields (e.g. CPU limit 1001m) instead of resetting to
			// the manifest default (900m).
			r := newReconcilerWithDeployer()
			reconcileUntilCurrent(r)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())

			container := managerContainer(dep)
			Expect(container).NotTo(BeNil())
			Expect(container.Resources.Limits.Cpu().String()).To(Equal("900m"))

			patchManagerCPULimit(dep, "1001m")

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			module.Spec.EnabledServices = platformv1alpha1.EnabledServices{TAS: true, LMES: true}
			Expect(k8sClient.Update(ctx, module)).To(Succeed())

			reconcileUntilCurrent(r)

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			container = managerContainer(dep)
			Expect(container).NotTo(BeNil())
			Expect(container.Resources.Limits.Cpu().String()).To(Equal("1001m"))
			Expect(deploymentEnableServicesArg(dep)).To(Equal("--enable-services=TAS,LMES"))
		})

		It("reverts CPU limits when opendatahub.io/managed=true", func() {
			r := newReconcilerWithDeployer()
			reconcileUntilCurrent(r)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())

			if dep.Annotations == nil {
				dep.Annotations = map[string]string{}
			}
			dep.Annotations[annotations.ManagedByODHOperator] = "true"
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			patchManagerCPULimit(dep, "1001m")

			reconcileUntilCurrent(r)

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: OperatorDeploymentName, Namespace: testNamespace,
			}, dep)).To(Succeed())
			container := managerContainer(dep)
			Expect(container).NotTo(BeNil())
			Expect(container.Resources.Limits.Cpu().String()).To(Equal("900m"))
		})

		It("records the module operator version in status.releases", func() {
			Version = "test-module-1.2.3"
			DeferCleanup(func() { Version = "unknown" })

			r := newReconciler()
			reconcileUntilCurrent(r)

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			release := module.Status.GetRelease("trustyai-operator-module")
			Expect(release).NotTo(BeNil())
			Expect(release.Version).To(Equal("test-module-1.2.3"))
		})

		It("updates the platform release when the platform version changes", func() {
			platformCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: PlatformConfigMapName, Namespace: testNamespace},
				Data:       map[string]string{PlatformVersionKey: "3.5.0"},
			}
			Expect(k8sClient.Create(ctx, platformCM)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, platformCM)).To(Succeed())
			})

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			module := &platformv1alpha1.TrustyAI{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.GetPlatformRelease()).To(Equal("3.5.0"))

			platformCM.Data[PlatformVersionKey] = "3.6.0"
			Expect(k8sClient.Update(ctx, platformCM)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.GetPlatformRelease()).To(Equal("3.6.0"))
		})
	})

	Context("dependency gate", func() {
		prometheusResource := schema.GroupResource{Group: prometheusGVK.Group, Resource: "prometheuses"}

		// The optional serving API is an observation, so a pass that stops on a
		// required dependency still has to refresh it. It used to be a
		// precondition, which RunAll evaluated even when another check asked to
		// stop, so reporting it after the gate left the last value in place for as
		// long as Prometheus was missing.
		It("refreshes the optional serving API condition when a required dependency stops the run", func() {
			module := &platformv1alpha1.TrustyAI{
				ObjectMeta: metav1.ObjectMeta{Name: trustyAIInstanceName},
			}
			Expect(k8sClient.Create(ctx, module)).To(Succeed())

			// A stale observation from an earlier pass, when KServe was installed.
			module.Status.Conditions = []common.Condition{{
				Type:               ConditionTypeKServeAvailable,
				Status:             metav1.ConditionTrue,
				Reason:             ConditionReasonServingAPIAvailable,
				Message:            "stale observation from an earlier pass",
				LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, module)).To(Succeed())

			r := newReconciler()
			r.SkipDependencyChecks = false
			r.Client = &dependencyStopClient{
				Client: k8sClient,
				// An empty mapper answers NoKindMatchError, the observation of an
				// install without KServe. The suite's envtest cluster installs the
				// InferenceService CRD for other fixtures, so the real mapper cannot
				// produce this case.
				mapper:  meta.NewDefaultRESTMapper([]schema.GroupVersion{}),
				listErr: errors.NewNotFound(prometheusResource, ""),
			}

			// The first pass only adds the finalizer and asks for a requeue.
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			Expect(module.Status.Phase).To(Equal(common.PhaseNotReady))

			deps := moduleCondition(module, ConditionTypeDependenciesAvailable)
			Expect(deps).NotTo(BeNil())
			Expect(deps.Status).To(Equal(metav1.ConditionFalse))
			prometheus := moduleCondition(module, ConditionTypePrometheusAvailable)
			Expect(prometheus).NotTo(BeNil())
			Expect(prometheus.Status).To(Equal(metav1.ConditionFalse))
			Expect(prometheus.Reason).To(Equal("NotInstalled"))

			// A stale True must not survive a pass that observed the API absent.
			serving := moduleCondition(module, ConditionTypeKServeAvailable)
			Expect(serving).NotTo(BeNil())
			Expect(serving.Status).To(Equal(metav1.ConditionFalse))
			Expect(serving.Reason).To(Equal(ConditionReasonServingAPINotInstalled))

			// The gate still stopped the run: nothing was deployed, so provisioning was
			// never reported as succeeded.
			if provisioning := moduleCondition(module, string(common.ConditionTypeProvisioningSucceeded)); provisioning != nil {
				Expect(provisioning.Status).NotTo(Equal(metav1.ConditionTrue))
			}
		})

		DescribeTable("reports Prometheus availability as unknown when no status can be read",
			func(skipChecks bool, reason, message string, gateAndReadyStatus metav1.ConditionStatus) {
				module := &platformv1alpha1.TrustyAI{
					ObjectMeta: metav1.ObjectMeta{Name: trustyAIInstanceName, Finalizers: []string{FinalizerName}},
				}
				Expect(k8sClient.Create(ctx, module)).To(Succeed())

				dependencyClient := &dependencyStopClient{
					Client:  k8sClient,
					mapper:  k8sClient.RESTMapper(),
					listErr: errors.NewServiceUnavailable("Prometheus list unavailable"),
				}
				r := newReconciler()
				r.SkipDependencyChecks = skipChecks
				r.Client = dependencyClient

				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())
				Expect(dependencyClient.prometheusListed).To(Equal(!skipChecks))
				Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())

				availability := moduleCondition(module, ConditionTypePrometheusAvailable)
				Expect(availability).NotTo(BeNil())
				Expect(availability.Status).To(Equal(metav1.ConditionUnknown))
				Expect(availability.Reason).To(Equal(reason))
				Expect(availability.Message).To(ContainSubstring(message))
				Expect(availability.Severity).To(Equal(common.ConditionSeverityInfo))
				Expect(availability.ObservedGeneration).To(Equal(module.Generation))

				deps := moduleCondition(module, ConditionTypeDependenciesAvailable)
				Expect(deps).NotTo(BeNil())
				Expect(deps.Status).To(Equal(gateAndReadyStatus))
				ready := moduleCondition(module, string(common.ConditionTypeReady))
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(gateAndReadyStatus))
			},
			Entry("when listing fails", false, "ReadFailed", "Prometheus list unavailable", metav1.ConditionUnknown),
			Entry("when checks are skipped", true, "ChecksSkipped", "Dependency checks skipped", metav1.ConditionTrue),
		)

		It("reports Prometheus outages and recovery while healthy workloads stay ready", func() {
			module := &platformv1alpha1.TrustyAI{
				ObjectMeta: metav1.ObjectMeta{Name: trustyAIInstanceName, Finalizers: []string{FinalizerName}},
			}
			Expect(k8sClient.Create(ctx, module)).To(Succeed())
			r := newReconciler()
			r.SkipDependencyChecks = false
			reconcileOnce := func() {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, typeNamespacedName, module)).To(Succeed())
			}
			expectAvailability := func(status metav1.ConditionStatus, reason string) *common.Condition {
				condition := moduleCondition(module, ConditionTypePrometheusAvailable)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(status))
				Expect(condition.Reason).To(Equal(reason))
				Expect(condition.Severity).To(Equal(common.ConditionSeverityInfo))
				Expect(condition.ObservedGeneration).To(Equal(module.Generation))
				return condition
			}

			reconcileOnce()
			Expect(module.Status.Phase).To(Equal(common.PhaseNotReady))
			Expect(moduleCondition(module, ConditionTypeDependenciesAvailable).Status).To(Equal(metav1.ConditionFalse))
			expectAvailability(metav1.ConditionFalse, "NoInstances")

			prometheus := &unstructured.Unstructured{}
			prometheus.SetGroupVersionKind(prometheusGVK)
			prometheus.SetNamespace(testNamespace)
			prometheus.SetName("hollow")
			Expect(k8sClient.Create(ctx, prometheus)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, prometheus)

			reconcileOnce()
			Expect(module.Status.Phase).To(Equal(common.PhaseReady))
			dependency := moduleCondition(module, ConditionTypeDependenciesAvailable)
			Expect(dependency.Status).To(Equal(metav1.ConditionTrue))
			Expect(dependency.Reason).To(Equal("PreConditionSucceeded"))
			Expect(dependency.Message).To(Equal("At least one Prometheus instance exists"))
			Expect(expectAvailability(metav1.ConditionFalse, "InstanceNotRunning").Message).
				To(ContainSubstring("default/hollow — no availability status reported"))

			const readyType = string(common.ConditionTypeReady)
			reconcileOnce()
			ready := moduleCondition(module, readyType)
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			setReplicas := func(replicas int64) {
				Expect(unstructured.SetNestedField(prometheus.Object, replicas, "status", "availableReplicas")).To(Succeed())
				Expect(k8sClient.Status().Update(ctx, prometheus)).To(Succeed())
				reconcileOnce()
				Expect(moduleCondition(module, readyType)).To(Equal(ready))
			}
			setReplicas(1)
			expectAvailability(metav1.ConditionTrue, "Available")
			setReplicas(0)
			expectAvailability(metav1.ConditionFalse, "InstanceNotRunning")
			setReplicas(1)
			expectAvailability(metav1.ConditionTrue, "Available")

			Expect(unstructured.SetNestedField(prometheus.Object, true, "spec", "paused")).To(Succeed())
			Expect(k8sClient.Update(ctx, prometheus)).To(Succeed())
			reconcileOnce()
			Expect(expectAvailability(metav1.ConditionFalse, "InstanceNotRunning").Message).
				To(ContainSubstring("reconciliation is paused"))
			Expect(moduleCondition(module, readyType)).To(Equal(ready))

			unstructured.RemoveNestedField(prometheus.Object, "spec", "paused")
			Expect(k8sClient.Update(ctx, prometheus)).To(Succeed())
			unstructured.RemoveNestedField(prometheus.Object, "status", "availableReplicas")
			setAvailableCondition := func(observedGeneration int64) {
				Expect(unstructured.SetNestedSlice(prometheus.Object, []interface{}{
					map[string]interface{}{"type": "Available", "status": "True", "observedGeneration": observedGeneration},
				}, "status", "conditions")).To(Succeed())
				Expect(k8sClient.Status().Update(ctx, prometheus)).To(Succeed())
				reconcileOnce()
				Expect(moduleCondition(module, readyType)).To(Equal(ready))
			}
			generation := prometheus.GetGeneration()
			Expect(generation).To(BeNumerically(">", 1))
			setAvailableCondition(generation - 1)
			Expect(expectAvailability(metav1.ConditionFalse, "InstanceNotRunning").Message).
				To(ContainSubstring("availability condition is stale"))

			setAvailableCondition(generation)
			expectAvailability(metav1.ConditionTrue, "Available")
		})
	})
})

// dependencyStopClient makes the required Prometheus check stop the run and
// answers the optional API mapping from a stub, so a spec can observe both
// outcomes without depending on what the shared envtest cluster installs.
type dependencyStopClient struct {
	client.Client
	mapper           meta.RESTMapper
	listErr          error
	prometheusListed bool
}

func (s *dependencyStopClient) RESTMapper() meta.RESTMapper { return s.mapper }

func (s *dependencyStopClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if unstructuredList, ok := list.(*unstructured.UnstructuredList); ok {
		gvk := unstructuredList.GroupVersionKind()
		if gvk.Group == "monitoring.coreos.com" && (gvk.Kind == "Prometheus" || gvk.Kind == "PrometheusList") {
			s.prometheusListed = true
			return s.listErr
		}
	}

	return s.Client.List(ctx, list, opts...)
}

func deploymentEnableServicesArg(dep *appsv1.Deployment) string {
	for i := range dep.Spec.Template.Spec.Containers {
		container := dep.Spec.Template.Spec.Containers[i]
		if container.Name != ManagerContainerName {
			continue
		}
		for _, arg := range container.Args {
			if len(arg) > len("--enable-services=") && arg[:len("--enable-services=")] == "--enable-services=" {
				return arg
			}
		}
	}
	return ""
}

func findCondition(conditions []common.Condition, condType string) *common.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}
