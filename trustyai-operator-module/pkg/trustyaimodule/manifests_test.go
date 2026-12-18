package trustyaimodule

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1alpha1 "github.com/trustyai-explainability/trustyai-operator-module/pkg/apis/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func operatorDeployment(containers ...map[string]interface{}) unstructured.Unstructured {
	items := make([]interface{}, 0, len(containers))
	for _, c := range containers {
		items = append(items, c)
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]interface{}{
			"name": OperatorDeploymentName,
		},
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": items,
				},
			},
		},
	}}
}

var _ = Describe("enabledServiceNames", func() {
	It("returns only the enabled services", func() {
		Expect(enabledServiceNames(platformv1alpha1.EnabledServices{TAS: true})).To(ConsistOf("TAS"))
	})

	It("returns all services when none are explicitly enabled", func() {
		Expect(enabledServiceNames(platformv1alpha1.EnabledServices{})).To(ConsistOf(
			"TAS", "EVALHUB", "NEMO_GUARDRAILS",
		))
	})

	It("drops the retired LMES selection", func() {
		Expect(enabledServiceNames(platformv1alpha1.EnabledServices{LMES: true})).To(ConsistOf(
			"TAS", "EVALHUB", "NEMO_GUARDRAILS",
		))
		Expect(enabledServiceNames(platformv1alpha1.EnabledServices{TAS: true, LMES: true})).To(ConsistOf("TAS"))
	})
})

var _ = Describe("effectiveEnabledServices", func() {
	It("forces NeMo Guardrails only in MCP mode", func() {
		services := effectiveEnabledServices(platformv1alpha1.EnabledServices{
			TAS: true, LMES: true, EvalHub: true,
		}, true)

		Expect(services).To(Equal(platformv1alpha1.EnabledServices{NemoGuardrails: true}))
	})

	It("preserves normal service selection outside MCP mode", func() {
		services := effectiveEnabledServices(platformv1alpha1.EnabledServices{TAS: true}, false)
		Expect(services).To(Equal(platformv1alpha1.EnabledServices{TAS: true}))
	})

	It("defaults an LMES-only selection to the full service set", func() {
		services := effectiveEnabledServices(platformv1alpha1.EnabledServices{LMES: true}, false)
		Expect(services).To(Equal(platformv1alpha1.EnabledServices{
			TAS: true, EvalHub: true, NemoGuardrails: true,
		}))
	})

	It("keeps an explicit selection when LMES is mixed in", func() {
		services := effectiveEnabledServices(platformv1alpha1.EnabledServices{TAS: true, LMES: true}, false)
		Expect(services).To(Equal(platformv1alpha1.EnabledServices{TAS: true, LMES: true}))
	})

	It("aligns deployment args and health checkers for an LMES-only selection", func() {
		es := platformv1alpha1.EnabledServices{LMES: true}
		resolved := effectiveEnabledServices(es, false)

		Expect(enabledServiceNames(resolved)).To(ConsistOf("TAS", "EVALHUB", "NEMO_GUARDRAILS"))

		checkerNames := []string{}
		for _, checker := range (&TrustyAIModuleReconciler{}).buildHealthCheckers(resolved) {
			checkerNames = append(checkerNames, checker.Name())
		}
		Expect(checkerNames).To(ConsistOf("TAS", "EVALHUB", "NEMO_GUARDRAILS"))
	})
})

var _ = Describe("selectOverlay", func() {
	It("selects the MCP overlay regardless of platform", func() {
		Expect(selectOverlay("/manifests", true)).To(Equal("/manifests/overlays/mcp-guardrails"))
	})

	It("selects the platform overlay when MCP mode is disabled", func() {
		old := os.Getenv("ODH_PLATFORM_TYPE")
		DeferCleanup(func() { _ = os.Setenv("ODH_PLATFORM_TYPE", old) })
		Expect(os.Setenv("ODH_PLATFORM_TYPE", "rhoai-self-managed")).To(Succeed())

		Expect(selectOverlay("/manifests", false)).To(Equal("/manifests/overlays/rhoai"))
	})
})

var _ = Describe("filterUnsupportedResources", func() {
	It("omits aggregated ClusterRoles but keeps ordinary resources", func() {
		aggregated := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata":   map[string]interface{}{"name": "aggregated-role"},
			"aggregationRule": map[string]interface{}{
				"clusterRoleSelectors": []interface{}{},
			},
		}}
		ordinary := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata":   map[string]interface{}{"name": "ordinary-role"},
		}}

		filtered := filterUnsupportedResources([]unstructured.Unstructured{aggregated, ordinary})
		Expect(filtered).To(HaveLen(1))
		Expect(filtered[0].GetName()).To(Equal("ordinary-role"))
	})
})

var _ = Describe("injectEnabledServices", func() {
	It("sets --enable-services on the manager container of the operator Deployment", func() {
		objs := []unstructured.Unstructured{
			operatorDeployment(map[string]interface{}{"name": ManagerContainerName}),
		}

		Expect(injectEnabledServices(objs, platformv1alpha1.EnabledServices{TAS: true, LMES: true})).To(Succeed())

		containers, found, err := unstructured.NestedSlice(objs[0].Object, "spec", "template", "spec", "containers")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(containers).To(HaveLen(1))

		container, ok := containers[0].(map[string]interface{})
		Expect(ok).To(BeTrue())
		Expect(container["args"]).To(Equal([]interface{}{"--enable-services=TAS"}))
	})

	It("ignores non-Deployment and non-matching-name objects", func() {
		other := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]interface{}{"name": OperatorDeploymentName},
		}}
		objs := []unstructured.Unstructured{other}

		Expect(injectEnabledServices(objs, platformv1alpha1.EnabledServices{TAS: true})).To(Succeed())
		Expect(objs[0]).To(Equal(other))
	})

	It("leaves sidecar containers untouched", func() {
		objs := []unstructured.Unstructured{
			operatorDeployment(
				map[string]interface{}{"name": "sidecar", "args": []interface{}{"--existing"}},
				map[string]interface{}{"name": ManagerContainerName},
			),
		}

		Expect(injectEnabledServices(objs, platformv1alpha1.EnabledServices{TAS: true})).To(Succeed())

		containers, _, _ := unstructured.NestedSlice(objs[0].Object, "spec", "template", "spec", "containers")
		sidecar := containers[0].(map[string]interface{})
		manager := containers[1].(map[string]interface{})
		Expect(sidecar["args"]).To(Equal([]interface{}{"--existing"}))
		Expect(manager["args"]).To(Equal([]interface{}{"--enable-services=TAS"}))
	})

	It("preserves unrelated manager arguments", func() {
		objs := []unstructured.Unstructured{
			operatorDeployment(map[string]interface{}{
				"name": ManagerContainerName,
				"args": []interface{}{"--leader-elect", "--enable-services", "OLD"},
			}),
		}

		Expect(injectEnabledServices(objs, platformv1alpha1.EnabledServices{TAS: true})).To(Succeed())

		containers, _, _ := unstructured.NestedSlice(objs[0].Object, "spec", "template", "spec", "containers")
		manager := containers[0].(map[string]interface{})
		Expect(manager["args"]).To(Equal([]interface{}{"--leader-elect", "--enable-services=TAS"}))
	})
})
