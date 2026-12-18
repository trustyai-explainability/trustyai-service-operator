package nemo_guardrails

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"

	routev1 "github.com/openshift/api/route/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/tas"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("NemoGuardrails Controller", func() {
	const (
		resourceName      = "test-nemoguardrails"
		namespace         = "test"
		operatorNamespace = "operator-ns"
		saName            = resourceName + "-serviceaccount"
		crbName           = resourceName + "-" + namespace + "-auth-delegator"
	)
	var (
		ctx                = context.Background()
		typeNamespacedName = types.NamespacedName{
			Name:      resourceName,
			Namespace: namespace,
		}
	)

	BeforeEach(func() {
		By("creating the test namespace")
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		err := k8sClient.Create(ctx, ns)
		if err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the operator namespace")
		op_ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: operatorNamespace,
			},
		}
		err = k8sClient.Create(ctx, op_ns)
		if err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the trustyai-service-operator-config ConfigMap required by NemoGuardrails")
		operatorConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      constants.ConfigMap,
				Namespace: operatorNamespace,
			},
			Data: map[string]string{
				nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails-server:latest",
				tas.KubeRBACProxyName:  "quay.io/opendatahub/odh-kube-rbac-proxy:odh-stable",
			},
		}
		err = k8sClient.Create(ctx, operatorConfigMap)
		if err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the nemo-config ConfigMap required by NemoGuardrails")
		nemoConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nemo-config",
				Namespace: namespace,
			},
			Data: map[string]string{
				"actions.py":  "# dummy actions",
				"config.yaml": "dummy: config",
			},
		}
		err = k8sClient.Create(ctx, nemoConfigMap)
		if err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		By("creating the custom resource for the Kind NemoGuardrails")
		nemoguardrail := &nemoguardrailsv1alpha1.NemoGuardrails{}
		err = k8sClient.Get(ctx, typeNamespacedName, nemoguardrail)
		if err != nil && errors.IsNotFound(err) {
			log.FromContext(ctx).Info("Creating a new NemoGuardrails resource")
			resource := &nemoguardrailsv1alpha1.NemoGuardrails{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: namespace,
					Annotations: map[string]string{
						constants.AuthAnnotationKey: "true",
					},
				},
				Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
					NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{
						{
							Name:       "nemo-config",
							ConfigMaps: []string{"nemo-config"},
							Default:    true,
						},
					},
					Env: []corev1.EnvVar{
						{Name: "LOG_LEVEL", Value: "DEBUG"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		} else {
			log.FromContext(ctx).Info("Reusing old NemoGuardrails resource?")
		}
		nemoguardrail.DeletionTimestamp = nil
	})

	AfterEach(func() {
		resource := &nemoguardrailsv1alpha1.NemoGuardrails{}
		err := k8sClient.Get(ctx, typeNamespacedName, resource)
		if err == nil {
			By("Cleanup the specific resource instance NemoGuardrails")
			// Envtest has no garbage collector. Preserve identity before deletion
			// so cleanup cannot remove another CR's workload.
			deletedOwner := resource.DeepCopy()
			workloadNamespace := (&NemoGuardrailsReconciler{Namespace: operatorNamespace}).workloadNamespace(deletedOwner)
			desiredPolicy, policyErr := buildNemoGuardrailsNetworkPolicy(deletedOwner, workloadNamespace)
			Expect(policyErr).NotTo(HaveOccurred())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

			// Explicitly trigger reconciliation to handle finalizer removal
			controllerReconciler := &NemoGuardrailsReconciler{
				Client:    k8sClient,
				Scheme:    k8sClient.Scheme(),
				Namespace: operatorNamespace,
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// Wait for the resource to be deleted
			Eventually(func() bool {
				err := k8sClient.Get(ctx, typeNamespacedName, resource)
				return errors.IsNotFound(err)
			}, time.Second*5, time.Millisecond*100).Should(BeTrue())

			// Envtest has no garbage collector. The finalizer cleanup above already
			// removes the owned Deployment and operand NetworkPolicy; delete them
			// here only if anything is left, and only after verifying ownership.
			deployment := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: deletedOwner.Name, Namespace: workloadNamespace}, deployment); err == nil {
				Expect(utils.IsOwnedBy(deployment, deletedOwner)).To(BeTrue())
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			} else {
				Expect(errors.IsNotFound(err)).To(BeTrue())
			}
			policy := &networkingv1.NetworkPolicy{}
			policyKey := types.NamespacedName{Name: desiredPolicy.Policy.Name, Namespace: workloadNamespace}
			if err := k8sClient.Get(ctx, policyKey, policy); err == nil {
				Expect(utils.IsOwnedBy(policy, deletedOwner)).To(BeTrue())
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			} else {
				Expect(errors.IsNotFound(err)).To(BeTrue())
			}

			// ClusterRoleBinding should be deleted - oinly check CRB due to envtest issues
			Eventually(func() bool {
				// Use unstructured to check for CRB since it's cluster-scoped
				crb := &rbacv1.ClusterRoleBinding{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: crbName, Namespace: namespace}, crb)
				return errors.IsNotFound(err)
			}, time.Second*2, time.Millisecond*100).Should(BeTrue())
		}
	})

	It("should successfully reconcile the resource and create a Deployment", func() {
		By("Reconciling the created resource")
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment was created")
		Eventually(func() error {
			deployment := &appsv1.Deployment{}
			return k8sClient.Get(ctx, typeNamespacedName, deployment)
		}, time.Second*10, time.Millisecond*100).Should(Succeed())

		By("Checking if the Service was created")
		Eventually(func() error {
			service := &corev1.Service{}
			return k8sClient.Get(ctx, typeNamespacedName, service)
		}, time.Second*10, time.Millisecond*100).Should(Succeed())
	})

	It("should update the CA status after reconciliation", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the CA status is set")
		Eventually(func() bool {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			err := k8sClient.Get(ctx, typeNamespacedName, nemo)
			if err != nil {
				return false
			}
			return nemo.Status.CA != nil
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("reports a proxy TLS profile failure on the resource and recovers", func() {
		previous, previousErr := pkgtls.CurrentProxyTLSArguments(), pkgtls.CurrentProxyTLSArgumentsError()
		defer pkgtls.SetProxyTLSArguments(previous, previousErr)
		pkgtls.SetProxyTLSArguments(pkgtls.ProxyTLSArguments{}, stderrors.New("cannot serve HTTP/2 with the selected TLS 1.2 cipher list"))

		recorder := record.NewFakeRecorder(10)
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
			Recorder:  recorder,
		}

		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).To(MatchError(ContainSubstring(pkgtls.ProxyTLSProfileUnsupportedMessage)))

		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		Expect(nemo.Status.Phase).To(Equal(utils.PhaseError))
		deploymentCondition := utils.GetStatusCondition(nemo.Status.Conditions, "DeploymentReady")
		Expect(deploymentCondition).NotTo(BeNil())
		Expect(deploymentCondition.Reason).To(Equal(pkgtls.ReasonProxyTLSProfileUnsupported))
		Expect(deploymentCondition.Status).To(Equal(corev1.ConditionFalse))
		completeCondition := utils.GetStatusCondition(nemo.Status.Conditions, utils.ConditionReconcileComplete)
		Expect(completeCondition).NotTo(BeNil())
		Expect(completeCondition.Reason).To(Equal(pkgtls.ReasonProxyTLSProfileUnsupported))
		Expect(completeCondition.Status).To(Equal(corev1.ConditionFalse))
		select {
		case event := <-recorder.Events:
			Expect(event).To(ContainSubstring(pkgtls.ReasonProxyTLSProfileUnsupported))
		default:
			Fail("expected a warning event for the unusable proxy TLS profile")
		}

		// Recovery: once the profile is usable the render succeeds and the status
		// pass replaces the TLS reason with ordinary readiness reporting.
		pkgtls.SetProxyTLSArguments(previous, nil)
		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			current := &nemoguardrailsv1alpha1.NemoGuardrails{}
			if err := k8sClient.Get(ctx, typeNamespacedName, current); err != nil {
				return ""
			}
			if condition := utils.GetStatusCondition(current.Status.Conditions, "DeploymentReady"); condition != nil {
				return condition.Reason
			}
			return ""
		}, time.Second*10, time.Millisecond*100).ShouldNot(Equal(pkgtls.ReasonProxyTLSProfileUnsupported))
	})

	It("should add user environment variables to the deployment", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment contains the user-provided environment variable")
		Eventually(func() bool {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return false
			}
			for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
				if env.Name == "LOG_LEVEL" && env.Value == "DEBUG" {
					return true
				}
			}
			return false
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("should set CONFIG_ID env var to the default config", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment contains the CONFIG_ID environment variable")
		Eventually(func() bool {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return false
			}
			for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
				if env.Name == "CONFIG_ID" && env.Value == "nemo-config" {
					return true
				}
			}
			return false
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("should default to 1 replica when replicas is not set in CR spec", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment defaults to 1 replica")
		Eventually(func() int32 {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil || deployment.Spec.Replicas == nil {
				return 0
			}
			return *deployment.Spec.Replicas
		}, time.Second*10, time.Millisecond*100).Should(Equal(int32(1)))
	})

	It("should set deployment replicas from CR spec", func() {
		By("Updating the NemoGuardrails resource with replicas=3")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		replicas := int32(3)
		nemo.Spec.Replicas = &replicas
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment has 3 replicas")
		Eventually(func() int32 {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil || deployment.Spec.Replicas == nil {
				return 0
			}
			return *deployment.Spec.Replicas
		}, time.Second*10, time.Millisecond*100).Should(Equal(int32(3)))
	})

	It("should set a config hash annotation on the deployment pod template", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment has the config hash annotation")
		Eventually(func() string {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return ""
			}
			return deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]
		}, time.Second*10, time.Millisecond*100).ShouldNot(BeEmpty())
	})

	It("should update the deployment when ConfigMap content changes", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		By("Performing initial reconciliation")
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Recording the initial config hash")
		var initialHash string
		Eventually(func() string {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return ""
			}
			initialHash = deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]
			return initialHash
		}, time.Second*10, time.Millisecond*100).ShouldNot(BeEmpty())

		By("Updating the ConfigMap content")
		configMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "nemo-config", Namespace: namespace}, configMap)).To(Succeed())
		configMap.Data["config.yaml"] = "updated: config"
		Expect(k8sClient.Update(ctx, configMap)).To(Succeed())

		By("Reconciling again after ConfigMap change")
		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking that the config hash annotation has changed")
		Eventually(func() bool {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return false
			}
			newHash := deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]
			return newHash != "" && newHash != initialHash
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("should not update the deployment when ConfigMap content is unchanged", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		By("Performing initial reconciliation")
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Recording the initial config hash and resource version")
		var initialHash string
		var initialResourceVersion string
		Eventually(func() string {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return ""
			}
			initialHash = deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]
			initialResourceVersion = deployment.ResourceVersion
			return initialHash
		}, time.Second*10, time.Millisecond*100).ShouldNot(BeEmpty())

		By("Reconciling again without any changes")
		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking that the deployment was not updated")
		deployment := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, deployment)).To(Succeed())
		Expect(deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]).To(Equal(initialHash))
		Expect(deployment.ResourceVersion).To(Equal(initialResourceVersion))
	})

	It("should preserve and propagate optional resources and claims", func() {
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		r := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: operatorNamespace}
		ca, cms, _ := r.LoadCAConfigs(ctx, log.FromContext(ctx), *nemo, r.workloadNamespace(nemo))
		baseline, err := r.createDeployment(ctx, nemo, ca, cms)
		Expect(err).NotTo(HaveOccurred())
		Expect(baseline.Spec.Template.Spec.ResourceClaims).To(BeEmpty())
		Expect(baseline.Spec.Template.Spec.Containers[0].Resources).To(Equal(corev1.ResourceRequirements{}))

		claims := []corev1.PodResourceClaim{
			{Name: "gpu", ResourceClaimTemplateName: ptr.To("gpu-template")},
			{Name: "existing", ResourceClaimName: ptr.To("existing-claim")},
		}
		resources := &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			Claims:   []corev1.ResourceClaim{{Name: "gpu"}, {Name: "existing"}},
		}
		nemo.Spec.Resources = resources
		nemo.Spec.Template = &nemoguardrailsv1alpha1.NemoGuardrailsTemplate{
			Pod: &nemoguardrailsv1alpha1.NemoGuardrailsPodTemplate{ResourceClaims: claims},
		}
		data, err := json.Marshal(nemo)
		Expect(err).NotTo(HaveOccurred())
		roundTrip := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(json.Unmarshal(data, roundTrip)).To(Succeed())
		Expect(roundTrip.Spec).To(Equal(nemo.Spec))
		Expect(k8sClient.Update(ctx, roundTrip)).To(Succeed())
		Expect(k8sClient.Get(ctx, typeNamespacedName, roundTrip)).To(Succeed())
		deployment, err := r.createDeployment(ctx, roundTrip, ca, cms)
		Expect(err).NotTo(HaveOccurred())
		Expect(deployment.Spec.Template.Spec.ResourceClaims).To(Equal(claims))
		Expect(deployment.Spec.Template.Spec.Containers[0].Resources).To(Equal(*resources))

		// Only the pod claims and app resources change; other containers retain their defaults.
		deployment.Spec.Template.Spec.ResourceClaims = nil
		deployment.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		Expect(deployment).To(Equal(baseline))
		roundTrip.Spec.Resources = nil
		roundTrip.Spec.Template.Pod.ResourceClaims = nil
		reset, err := r.createDeployment(ctx, roundTrip, ca, cms)
		Expect(err).NotTo(HaveOccurred())
		Expect(reset).To(Equal(baseline))
	})

	It("should apply affinity to the deployment", func() {
		By("Updating the NemoGuardrails resource with pod anti-affinity")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		nemo.Spec.Template = &nemoguardrailsv1alpha1.NemoGuardrailsTemplate{
			Pod: &nemoguardrailsv1alpha1.NemoGuardrailsPodTemplate{
				Affinity: &corev1.Affinity{
					PodAntiAffinity: &corev1.PodAntiAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
							{
								Weight: 100,
								PodAffinityTerm: corev1.PodAffinityTerm{
									LabelSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"app": resourceName},
									},
									TopologyKey: "kubernetes.io/hostname",
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment has the pod anti-affinity")
		Eventually(func() bool {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return false
			}
			return deployment.Spec.Template.Spec.Affinity != nil &&
				deployment.Spec.Template.Spec.Affinity.PodAntiAffinity != nil &&
				len(deployment.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) == 1
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("should apply tolerations to the deployment", func() {
		By("Updating the NemoGuardrails resource with tolerations")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		nemo.Spec.Template = &nemoguardrailsv1alpha1.NemoGuardrailsTemplate{
			Pod: &nemoguardrailsv1alpha1.NemoGuardrailsPodTemplate{
				Tolerations: []corev1.Toleration{
					{
						Key:      "nvidia.com/gpu",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
		}
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment has the toleration")
		Eventually(func() bool {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return false
			}
			for _, t := range deployment.Spec.Template.Spec.Tolerations {
				if t.Key == "nvidia.com/gpu" && t.Effect == corev1.TaintEffectNoSchedule {
					return true
				}
			}
			return false
		}, time.Second*10, time.Millisecond*100).Should(BeTrue())
	})

	It("should apply nodeSelector to the deployment", func() {
		By("Updating the NemoGuardrails resource with nodeSelector")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		nemo.Spec.Template = &nemoguardrailsv1alpha1.NemoGuardrailsTemplate{
			Pod: &nemoguardrailsv1alpha1.NemoGuardrailsPodTemplate{
				NodeSelector: map[string]string{"node-type": "guardrails"},
			},
		}
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the Deployment has the nodeSelector")
		Eventually(func() map[string]string {
			deployment := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, deployment)
			if err != nil {
				return nil
			}
			return deployment.Spec.Template.Spec.NodeSelector
		}, time.Second*10, time.Millisecond*100).Should(HaveKeyWithValue("node-type", "guardrails"))
	})

	It("should set the manifest discoverability annotation on the CR", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking if the CR has the manifest URL annotation")
		expectedURL := "https://" + resourceName + "." + namespace + ".svc" + manifestAdminPort + manifestPath
		Eventually(func() string {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			err := k8sClient.Get(ctx, typeNamespacedName, nemo)
			if err != nil {
				return ""
			}
			return nemo.Annotations[manifestAnnotationKey]
		}, time.Second*10, time.Millisecond*100).Should(Equal(expectedURL))
	})

	It("should keep the manifest annotation stable across reconciles", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		By("Performing initial reconciliation")
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		var initialURL string
		Eventually(func() string {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			err := k8sClient.Get(ctx, typeNamespacedName, nemo)
			if err != nil {
				return ""
			}
			initialURL = nemo.Annotations[manifestAnnotationKey]
			return initialURL
		}, time.Second*10, time.Millisecond*100).ShouldNot(BeEmpty())

		By("Reconciling again without any changes")
		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		Expect(nemo.Annotations[manifestAnnotationKey]).To(Equal(initialURL))
	})

	It("should create a ServiceAccount and ClusterRoleBinding and delete them when the instance is deleted", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		// Check ServiceAccount and ClusterRoleBinding exist after reconciliation
		Eventually(func() error {
			sa := &corev1.ServiceAccount{}
			return k8sClient.Get(ctx, types.NamespacedName{Name: saName, Namespace: namespace}, sa)
		}, time.Second*10, time.Millisecond*100).Should(Succeed())

		Eventually(func() error {
			crb := &rbacv1.ClusterRoleBinding{}
			return k8sClient.Get(ctx, types.NamespacedName{Name: crbName, Namespace: namespace}, crb)
		}, time.Second*10, time.Millisecond*100).Should(Succeed())
	})

	It("should set status.endpoint to the internal Service address when auth is enabled", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		expectedEndpoint := fmt.Sprintf("https://%s.%s.svc.cluster.local", resourceName, namespace)

		By("Reconciling the resource (auth is enabled by default)")
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking that status.endpoint reports the internal Service address")
		Eventually(func() string {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			if err := k8sClient.Get(ctx, typeNamespacedName, nemo); err != nil {
				return ""
			}
			return nemo.Status.Endpoint
		}, time.Second*10, time.Millisecond*100).Should(Equal(expectedEndpoint))

		By("Patching exposeRoute=false and reconciling should not affect the internal endpoint")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		exposeFalse := false
		nemo.Spec.ExposeRoute = &exposeFalse
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		Consistently(func() string {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			if err := k8sClient.Get(ctx, typeNamespacedName, nemo); err != nil {
				return "unexpected-get-error"
			}
			return nemo.Status.Endpoint
		}, time.Second*2, time.Millisecond*100).Should(Equal(expectedEndpoint))
	})

	It("should not set status.endpoint when auth is disabled even if the Route is exposed", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		By("Disabling auth on the CR while keeping exposeRoute at its default (true)")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		nemo.Annotations[constants.AuthAnnotationKey] = "false"
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		By("Reconciling")
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: typeNamespacedName,
		})
		Expect(err).NotTo(HaveOccurred())

		By("Checking that status.endpoint stays empty")
		Consistently(func() string {
			nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
			if err := k8sClient.Get(ctx, typeNamespacedName, nemo); err != nil {
				return "unexpected-get-error"
			}
			return nemo.Status.Endpoint
		}, time.Second*2, time.Millisecond*100).Should(BeEmpty())
	})

	It("should not delete an unrelated route that shares the CR name", func() {
		const collisionName = "nemoguardrails-collision"
		collisionKey := types.NamespacedName{Name: collisionName, Namespace: namespace}

		By("Pre-creating an unrelated Route with no owner reference")
		unrelatedRoute := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      collisionName,
				Namespace: namespace,
			},
			Spec: routev1.RouteSpec{
				To: routev1.RouteTargetReference{
					Kind: "Service",
					Name: "some-other-service",
				},
			},
		}
		Expect(k8sClient.Create(ctx, unrelatedRoute)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, unrelatedRoute)
		})

		By("Creating a NemoGuardrails CR with the same name and exposeRoute=false")
		exposeFalse := false
		collisionCR := &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				Name:      collisionName,
				Namespace: namespace,
				Annotations: map[string]string{
					constants.AuthAnnotationKey: "true",
				},
			},
			Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
				NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{
					{Name: "nemo-config", ConfigMaps: []string{"nemo-config"}, Default: true},
				},
				ExposeRoute: &exposeFalse,
			},
		}
		Expect(k8sClient.Create(ctx, collisionCR)).To(Succeed())
		DeferCleanup(func() {
			cr := &nemoguardrailsv1alpha1.NemoGuardrails{}
			if err := k8sClient.Get(ctx, collisionKey, cr); err == nil {
				_ = k8sClient.Delete(ctx, cr)
				controllerReconciler := &NemoGuardrailsReconciler{
					Client:    k8sClient,
					Scheme:    k8sClient.Scheme(),
					Namespace: operatorNamespace,
				}
				_, _ = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: collisionKey})
			}
		})

		By("Reconciling with exposeRoute=false")
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}
		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: collisionKey})
		Expect(err).NotTo(HaveOccurred())

		By("Verifying the unrelated Route was not deleted")
		Consistently(func() error {
			route := &routev1.Route{}
			return k8sClient.Get(ctx, collisionKey, route)
		}, time.Second*10, time.Millisecond*250).Should(Succeed())
	})

	It("should delete the route when exposeRoute is patched from true to false", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		routeKey := types.NamespacedName{Name: resourceName, Namespace: namespace}

		By("Removing any pre-existing route left by prior specs")
		staleRoute := &routev1.Route{}
		if err := k8sClient.Get(ctx, routeKey, staleRoute); err == nil {
			Expect(k8sClient.Delete(ctx, staleRoute)).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, routeKey, staleRoute)
				return errors.IsNotFound(err)
			}, time.Second*10, time.Millisecond*250).Should(BeTrue())
		}

		By("Setting exposeRoute=true and reconciling")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		exposeTrue := true
		nemo.Spec.ExposeRoute = &exposeTrue
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())

		By("Verifying the Route was created")
		Eventually(func() error {
			route := &routev1.Route{}
			return k8sClient.Get(ctx, routeKey, route)
		}, time.Second*10, time.Millisecond*250).Should(Succeed())

		By("Patching exposeRoute=false and reconciling")
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		exposeFalse := false
		nemo.Spec.ExposeRoute = &exposeFalse
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())

		By("Verifying the Route was deleted")
		Eventually(func() bool {
			route := &routev1.Route{}
			err := k8sClient.Get(ctx, routeKey, route)
			return errors.IsNotFound(err)
		}, time.Second*10, time.Millisecond*250).Should(BeTrue())
	})

	It("should use the admin proxy port for an authenticated manifest url", func() {
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				Name:      resourceName,
				Namespace: namespace,
				Annotations: map[string]string{
					constants.AuthAnnotationKey: "true",
				},
			},
		}
		Expect(buildManifestURL(nemo, namespace)).To(Equal(
			"https://" + resourceName + "." + namespace + ".svc" +
				manifestAdminPort + manifestPath,
		))
	})

	It("should use the direct Service URL for an unauthenticated manifest URL", func() {
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				Name:      resourceName,
				Namespace: namespace,
			},
		}
		Expect(buildManifestURL(nemo, namespace)).To(Equal(
			"http://" + resourceName + "." + namespace + ".svc" + manifestPath,
		))
	})

	It("should use the prefixed Service identity for a cross-namespace workload", func() {
		infraNamespace := "redhat-ai-gateway-infra"
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				Name:      resourceName,
				Namespace: namespace,
				Annotations: map[string]string{
					constants.AuthAnnotationKey: "true",
				},
			},
		}
		identity := newWorkloadIdentity(nemo, infraNamespace)
		Expect(identity.Name).NotTo(Equal(resourceName))
		Expect(buildManifestURL(nemo, infraNamespace)).To(Equal(
			"https://" + identity.Name + "." + infraNamespace + ".svc" +
				manifestAdminPort + manifestPath,
		))
	})

	It("should derive the written manifest URL from the live CR auth annotation", func() {
		controllerReconciler := &NemoGuardrailsReconciler{
			Client:    k8sClient,
			Scheme:    k8sClient.Scheme(),
			Namespace: operatorNamespace,
		}

		By("Starting from an auth-enabled CR with no manifest annotation")
		nemo := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		Expect(nemo.Annotations[constants.AuthAnnotationKey]).To(Equal("true"))
		delete(nemo.Annotations, manifestAnnotationKey)
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		By("Disabling auth on the live object while keeping auth=true in memory")
		Expect(k8sClient.Get(ctx, typeNamespacedName, nemo)).To(Succeed())
		inMemory := nemo.DeepCopy()
		inMemory.Annotations[constants.AuthAnnotationKey] = "true"
		delete(inMemory.Annotations, manifestAnnotationKey)

		nemo.Annotations[constants.AuthAnnotationKey] = "false"
		Expect(k8sClient.Update(ctx, nemo)).To(Succeed())

		By("ensureManifestAnnotation should write the unauthenticated URL from the live CR")
		Expect(controllerReconciler.ensureManifestAnnotation(ctx, inMemory, namespace)).To(Succeed())
		expectedURL := "http://" + resourceName + "." + namespace + ".svc" + manifestPath
		Expect(inMemory.Annotations[manifestAnnotationKey]).To(Equal(expectedURL))
		// Validated in-memory auth must not be overwritten by the live CR copy-back.
		Expect(inMemory.Annotations[constants.AuthAnnotationKey]).To(Equal("true"))

		live := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, live)).To(Succeed())
		Expect(live.Annotations[manifestAnnotationKey]).To(Equal(expectedURL))
		Expect(live.Annotations[constants.AuthAnnotationKey]).To(Equal("false"))
	})
})

var _ = Describe("NemoConfig schema validation", func() {
	const validationNamespace = "nemo-config-validation"

	var ctx = context.Background()

	// newNemoGuardrails builds a NemoGuardrails CR with a generated name carrying the given configs,
	// so each spec can attempt a create without colliding with its neighbours.
	newNemoGuardrails := func(configs ...nemoguardrailsv1alpha1.NemoConfig) *nemoguardrailsv1alpha1.NemoGuardrails {
		return &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "validation-",
				Namespace:    validationNamespace,
			},
			Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
				NemoConfigs: configs,
			},
		}
	}

	// newUnstructuredNemoGuardrails builds the same CR from a raw map, which is the only way to omit
	// a field entirely — the typed struct always serialises `name` and `configMaps`.
	newUnstructuredNemoGuardrails := func(config map[string]interface{}) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(nemoguardrailsv1alpha1.GroupVersion.WithKind("NemoGuardrails"))
		obj.SetGenerateName("validation-")
		obj.SetNamespace(validationNamespace)
		obj.Object["spec"] = map[string]interface{}{
			"nemoConfigs": []interface{}{config},
		}
		return obj
	}

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: validationNamespace}}
		err := k8sClient.Create(ctx, ns)
		if err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	Context("name", func() {
		It("should reject an empty name", func() {
			resource := newNemoGuardrails(nemoguardrailsv1alpha1.NemoConfig{
				Name:       "",
				ConfigMaps: []string{"pii-cm"},
			})
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.nemoConfigs[0].name"))
		})

		It("should reject an omitted name", func() {
			resource := newUnstructuredNemoGuardrails(map[string]interface{}{
				"configMaps": []interface{}{"pii-cm"},
			})
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("name"))
		})

		It("should reject a name containing characters that are invalid in a directory name", func() {
			resource := newNemoGuardrails(nemoguardrailsv1alpha1.NemoConfig{
				Name:       "pii/../etc",
				ConfigMaps: []string{"pii-cm"},
			})
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.nemoConfigs[0].name"))
		})

		It("should accept alphanumerics, dashes and underscores", func() {
			resource := newNemoGuardrails(nemoguardrailsv1alpha1.NemoConfig{
				Name:       "pii_redact-1",
				ConfigMaps: []string{"pii-cm"},
			})
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
	})

	Context("configMaps", func() {
		It("should reject an empty configMaps list", func() {
			resource := newNemoGuardrails(nemoguardrailsv1alpha1.NemoConfig{
				Name:       "pii",
				ConfigMaps: []string{},
			})
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.nemoConfigs[0].configMaps"))
		})

		It("should reject an omitted configMaps list", func() {
			resource := newUnstructuredNemoGuardrails(map[string]interface{}{
				"name": "pii",
			})
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configMaps"))
		})
	})

	Context("multiple configs", func() {
		It("should reject the whole CR when any config is missing its name", func() {
			resource := newNemoGuardrails(
				nemoguardrailsv1alpha1.NemoConfig{Name: "pii", ConfigMaps: []string{"pii-cm"}},
				nemoguardrailsv1alpha1.NemoConfig{Name: "", ConfigMaps: []string{"jailbreak-cm"}},
			)
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.nemoConfigs[1].name"))
		})

		It("should reject two configs sharing a name", func() {
			resource := newNemoGuardrails(
				nemoguardrailsv1alpha1.NemoConfig{Name: "pii", ConfigMaps: []string{"pii-cm"}},
				nemoguardrailsv1alpha1.NemoConfig{Name: "pii", ConfigMaps: []string{"other-pii-cm"}},
			)
			err := k8sClient.Create(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("nemoConfigs names must be unique"))
		})

		It("should reject a duplicate name introduced by an update", func() {
			resource := newNemoGuardrails(
				nemoguardrailsv1alpha1.NemoConfig{Name: "pii", ConfigMaps: []string{"pii-cm"}},
				nemoguardrailsv1alpha1.NemoConfig{Name: "jailbreak", ConfigMaps: []string{"jailbreak-cm"}},
			)
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}()

			resource.Spec.NemoConfigs[1].Name = "pii"
			err := k8sClient.Update(ctx, resource)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("nemoConfigs names must be unique"))
		})

		It("should accept distinct named configs that AIGuardrail checks can reference by configId", func() {
			resource := newNemoGuardrails(
				nemoguardrailsv1alpha1.NemoConfig{Name: "pii", ConfigMaps: []string{"pii-cm"}},
				nemoguardrailsv1alpha1.NemoConfig{Name: "jailbreak", ConfigMaps: []string{"jailbreak-cm"}},
			)
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
	})
})
