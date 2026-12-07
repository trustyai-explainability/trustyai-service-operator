package nemo_guardrails

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	templateParser "github.com/trustyai-explainability/trustyai-service-operator/controllers/nemo_guardrails/templates"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestGenerationChecksServiceReadyMatchesTemplate renders the real
// service.tmpl.yaml in authenticated checks-only mode and runs it through the
// same contract check EvalHub uses, so a template change that breaks the
// published guardrail endpoint fails here instead of silently disabling
// generation.
func TestGenerationChecksServiceReadyMatchesTemplate(t *testing.T) {
	scheme, owner := nemoNetworkPolicyFixture(t)
	owner.Annotations = map[string]string{constants.AuthAnnotationKey: "true", GenerationChecksAnnotation: "true"}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := utils.ServiceConfig{
		Name:          owner.Name,
		Namespace:     owner.Namespace,
		Owner:         owner,
		UseAuthProxy:  true,
		ChecksOnly:    true,
		WorkloadName:  owner.Name,
		SelectorName:  owner.Name,
		PortName:      owner.Name,
		AdminPortName: owner.Name + "-admin",
	}
	service, err := utils.DefineService(t.Context(), c, owner, config, serviceTemplate, templateParser.ParseResource)
	require.NoError(t, err)
	require.True(t, GenerationChecksServiceReady(service, owner))

	// An extra admin port moves the Service off the checks-only contract.
	extraPort := service.DeepCopy()
	extraPort.Spec.Ports = append(extraPort.Spec.Ports, corev1.ServicePort{
		Name: "admin", Protocol: corev1.ProtocolTCP, Port: 444, TargetPort: intstr.FromInt32(8444),
	})
	require.False(t, GenerationChecksServiceReady(extraPort, owner))

	// A foreign owner is rejected even when the shape matches.
	foreign := owner.DeepCopy()
	foreign.UID = "foreign-owner-uid"
	require.False(t, GenerationChecksServiceReady(service, foreign))
}
