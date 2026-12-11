/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nemo_guardrails

import (
	"context"

	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// buildManifestURL returns the in-cluster URL of the NeMo-Guardrails fork's
// capability manifest endpoint for the given CR. The Service name and
// namespace come from the resolved workload identity (same objects as the
// reconciled Service / status.Endpoint), not the CR name/namespace alone.
func buildManifestURL(nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, targetNamespace string) string {
	identity := newWorkloadIdentity(nemoGuardrails, targetNamespace)
	base := utils.GenerateNonTLSServiceURL(identity.Name, targetNamespace)
	if utils.RequiresAuth(nemoGuardrails) {
		base = utils.GenerateTLSServiceURL(identity.Name, targetNamespace) + manifestAdminPort
	}
	return base + manifestPath
}

// ensureManifestAnnotation sets the manifest discoverability annotation on
// the CR if it's missing or stale, so agents in the cluster can discover the
// manifest endpoint from the CR rather than relying on hardcoded
// configuration. This is best-effort metadata only: it does not require the
// manifest endpoint to actually be served by the deployed image, so it stays
// backwards-compatible with older NeMo-Guardrails deployments.
//
// The URL is always derived from the freshly fetched CR inside the conflict
// retry so a concurrent auth annotation change cannot pin a stale scheme or
// admin port. Only the manifest annotation key is copied back onto the
// caller's in-memory object so validated auth state for the rest of the
// reconcile pass is preserved.
func (r *NemoGuardrailsReconciler) ensureManifestAnnotation(ctx context.Context, nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, targetNamespace string) error {
	if desired := buildManifestURL(nemoGuardrails, targetNamespace); nemoGuardrails.Annotations[manifestAnnotationKey] == desired {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &nemoguardrailsv1alpha1.NemoGuardrails{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(nemoGuardrails), current); err != nil {
			return err
		}
		url := buildManifestURL(current, targetNamespace)
		if current.Annotations[manifestAnnotationKey] == url {
			setManifestAnnotationLocal(nemoGuardrails, url, current.ResourceVersion)
			return nil
		}
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		current.Annotations[manifestAnnotationKey] = url
		if err := r.Update(ctx, current); err != nil {
			return err
		}
		setManifestAnnotationLocal(nemoGuardrails, url, current.ResourceVersion)
		return nil
	})
}

func setManifestAnnotationLocal(nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, url, resourceVersion string) {
	if nemoGuardrails.Annotations == nil {
		nemoGuardrails.Annotations = map[string]string{}
	}
	nemoGuardrails.Annotations[manifestAnnotationKey] = url
	nemoGuardrails.ResourceVersion = resourceVersion
}
