package nemo_guardrails

import (
	"maps"

	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	corev1 "k8s.io/api/core/v1"
)

// generationChecksServingCertAnnotation asks OpenShift to inject the serving
// certificate secret the kube-rbac-proxy terminates TLS with.
const generationChecksServingCertAnnotation = "service.beta.openshift.io/serving-cert-secret-name"

// GenerationChecksServiceReady reports whether service matches the internal-only
// checks Service contract rendered from templates/service.tmpl.yaml: an owned
// ClusterIP with no external IPs, the authenticated TLS ports (443 -> 8443 and
// 444 -> 8444), the serving-certificate annotation, and the operand selector.
// The checks-only mode preserves the admin listener so NeMo remains
// operationally consistent with its non-evalhub shape while only the public
// listener is bound to the checks audience. The template derives the
// serving-certificate secret, the selector, and the Service name from the same
// workload name, so the check lives next to the template to keep a template
// change and its validation in sync.
func GenerationChecksServiceReady(service *corev1.Service, operand *nemoguardrailsv1alpha1.NemoGuardrails) bool {
	if service == nil || operand == nil || !utils.IsOwnedBy(service, operand) {
		return false
	}
	if service.Spec.Type != corev1.ServiceTypeClusterIP ||
		len(service.Spec.ExternalIPs) != 0 || len(service.Spec.Ports) != 2 ||
		service.Annotations[generationChecksServingCertAnnotation] != service.Name+"-tls" ||
		!maps.Equal(service.Spec.Selector, map[string]string{"app": service.Name, "component": service.Name}) {
		return false
	}
	hasPublic := false
	hasAdmin := false
	for _, port := range service.Spec.Ports {
		if port.Protocol != corev1.ProtocolTCP {
			return false
		}
		switch {
		case port.Port == 443 && port.TargetPort.IntVal == 8443:
			hasPublic = true
		case port.Port == 444 && port.TargetPort.IntVal == 8444:
			hasAdmin = true
		default:
			return false
		}
	}
	return hasPublic && hasAdmin
}
