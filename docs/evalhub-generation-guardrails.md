# EvalHub collection-generation guardrails release integration

The Operator reconciles a checks-only NeMo Service in the applications namespace when a release policy is configured. It grants the EvalHub job service accounts access to the named Service, restricts ingress to generation Pods in the instance namespace and its active tenant namespaces, and propagates the service CA as `ca-bundle.crt`. The worker's projected ServiceAccount token uses the HTTPS Service origin as its audience. The proxy admits the checks endpoint on the authenticated listener.

## Supply the release policy

Set `EVALHUB_GENERATION_GUARDRAILS_POLICY_CONFIGMAP` on the operator manager to the name of a versioned, immutable NeMo policy ConfigMap in the applications namespace. Enable both the EvalHub and NeMo controllers. Give the release operator exclusive write access to this namespace, including the policy and serving-CA ConfigMaps.

Use the Safety-approved policy with four English-only input checks (language, injection, exfiltration intent and topic relevance) and two blocking output checks (content safety and sensitive data). Place NeMo's `config.yaml` and any policy files it requires in the ConfigMap. Use a new name and policy version for each revision. The handoff prototype is an input-only starting point and logs raw text. The release policy needs explicit output blocking, independent exfiltration attribution and redacted logging. Pin classifier and embedding artifacts in the policy's own runtime settings and stage or mirror those revisions for disconnected operation.

Add a JSON annotation named `trustyai.opendatahub.io/evalhub-generation-guardrails-contract` to the ConfigMap. The following structure uses illustrative flow names and artifact identifiers. Populate the real names exactly as the approved server reports them.

```json
{
  "image": "quay.io/example/nemo@sha256:<release-digest>",
  "policy": {
    "version": "evalhub-ea1-v1",
    "input": {
      "language": "check English",
      "prompt_injection": "check injection",
      "exfiltration": "check exfiltration intent",
      "topic_relevance": "check evaluation topic"
    },
    "output": {
      "content_safety": "check output safety",
      "sensitive_data": "check sensitive output"
    }
  },
  "detectors": {
    "check English": "<language-detector-revision>",
    "check injection": "<injection-detector-revision>",
    "check exfiltration intent": "<exfiltration-detector-revision>",
    "check evaluation topic": "<embedding-and-reference-revision>",
    "check output safety": "<safety-detector-revision>",
    "check sensitive output": "<sensitive-data-policy-revision>"
  }
}
```

The image must match the digest-qualified image resolved through `RELATED_IMAGE_ODH_TRUSTYAI_NEMO_GUARDRAILS_SERVER_IMAGE` or the operator image ConfigMap. The proxy must support bound token audiences. OpenShift's serving CA controller supplies the Service TLS certificate and the trust bundle. In namespaces with egress isolation, allow TCP 8443 from this instance's generation Pods to the NeMo operand Pods in the applications namespace. Keep the existing DNS, EvalHub callback and generator allowances. The Operator installs the NeMo ingress rules. The generation worker's egress follows the tenant's existing policy.

When the policy, deployment or CA is unavailable, the Operator omits the guardrail configuration and reports `GenerationGuardrailsReady=False`. EvalHub continues serving existing resources and returns 503 for new generation requests. The condition reason distinguishes the states so an unset policy (the default `required` install) is not mistaken for a fault: `GuardrailsNotConfigured` means no policy is configured, `GuardrailsPolicyNotFound` means the configured policy ConfigMap is missing, `GuardrailsUnavailable` means the policy is present but the operand or its dependencies are not ready, and `GuardrailsConfigurationInvalid` reports a validation or reconcile error. For an explicitly designated development deployment, set `EVALHUB_DEV_DEPLOYMENT=true` and `EVALHUB_GENERATION_GUARDRAILS_MODE=dev_bypass` on the operator manager. Deploy product installations in the default `required` mode.

## Scope a temporary FVT manager

For a shared cluster test, run a temporary manager with only the EvalHub and NeMo
controllers enabled. Set `EVALHUB_FVT_INSTANCE` to the target EvalHub resource
as `namespace/name` and `EVALHUB_FVT_NEMO` to the generated NeMo resource in the
applications namespace. The generated name is `evalhub-checks-` followed by the
first 16 lowercase hex digits of SHA-256 of `namespace/name/UID` with no trailing
newline. Enable the policy on the temporary manager.

The filters limit reconciliation to those resources and limit generation
guardrail access to the EvalHub instance namespace. Keep one active manager
for the target instance and use the deployment's usual RBAC and webhook
credentials. Remove the temporary policy reference and wait for the manager
to clean up its NeMo operand before stopping it.

## Qualify the release

Use the exact NeMo image digest, policy revision, thresholds and staged detector revisions that will ship. Record the version combination and Safety approval. Use a generation Pod with the projected audience-bound token and the copied CA, then check the internal `POST /v1/guardrail/checks` endpoint with one message at a time.

- Verify input and output passes with all required per-message flow identities. Exercise short English, incidental foreign words and identifiers, legitimate safety goals, broad and borderline goals, a non-English goal, an off-topic goal, an injection attempt and a separately attributable exfiltration intent block.
- Check the two output blockers independently with synthetic content and verify that the server blocks without silently rewriting the checked proposal. Verify the EvalHub error code and category for each block.
- Confirm a caller with the wrong audience or ServiceAccount receives an authorization failure and an unauthorized namespace cannot reach the listener. Verify the absence of a Route and access to the checks endpoint only.
- Repeat with the 10,000-character goal limit, a proposal near the worker's supported byte limit, cold startup and a configured timeout. Save sanitized pass and block responses against the image digest and confirm EvalHub accepts their wire format. Include negative fixtures for unavailable, missing-rail, malformed and modified responses.

Repeat the checks with external egress blocked and the pinned detector artifacts available locally before declaring disconnected support.
