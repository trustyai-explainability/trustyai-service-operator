package nemo_guardrails

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/require"
	"github.com/trustyai-explainability/trustyai-service-operator/api/common"
	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestRewriteResourceRefs(t *testing.T) {
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nemo-guardrails",
			Namespace: "source-ns",
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			Env: []corev1.EnvVar{
				{
					Name: "SECRET_VALUE",
					ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "credentials"},
						Key:                  "token",
					}},
				},
				{
					Name: "CONFIG_VALUE",
					ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "settings"},
						Key:                  "endpoint",
					}},
				},
				{Name: "PLAIN_VALUE", Value: "unchanged"},
			},
		},
	}

	got := rewriteResourceRefs(cr, "infra-ns")
	require.Len(t, got, 3)
	require.Equal(t, "source-ns-nemo-guardrails-credentials", got[0].ValueFrom.SecretKeyRef.Name)
	require.Equal(t, "token", got[0].ValueFrom.SecretKeyRef.Key)
	require.Equal(t, "source-ns-nemo-guardrails-settings", got[1].ValueFrom.ConfigMapKeyRef.Name)
	require.Equal(t, "endpoint", got[1].ValueFrom.ConfigMapKeyRef.Key)
	require.Equal(t, corev1.EnvVar{Name: "PLAIN_VALUE", Value: "unchanged"}, got[2])

	// Rewriting the returned environment must not mutate the custom resource's spec.
	require.Equal(t, "credentials", cr.Spec.Env[0].ValueFrom.SecretKeyRef.Name)
	require.Equal(t, "settings", cr.Spec.Env[1].ValueFrom.ConfigMapKeyRef.Name)
}

func TestDeriveInfraNamespace(t *testing.T) {
	require.Equal(t, "redhat-ai-gateway-infra", deriveInfraNamespace("redhat-ods-applications", "my-cr-ns", true))
	require.Equal(t, "odh-ai-gateway-infra", deriveInfraNamespace("opendatahub", "my-cr-ns", true))
	require.Equal(t, "my-cr-ns", deriveInfraNamespace("some-custom-namespace", "my-cr-ns", true))

	// if not in AIGatewayMode, use CR namespace
	require.Equal(t, "my-cr-ns", deriveInfraNamespace("redhat-ods-applications", "my-cr-ns", false))
}

func TestCreateDeploymentUsesCRNamespaceOnUnknownPlatform(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nemo-guardrails",
			Namespace: "test-ns",
			UID:       "cr-uid",
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "nemo-config",
				ConfigMaps: []string{"nemo-config"},
			}},
		},
	}
	operatorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.ConfigMap, Namespace: "operator-ns"},
		Data:       map[string]string{nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails:test"},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "test-ns"},
		Data:       map[string]string{"config.yaml": "models: []"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(operatorConfig, userConfig).Build()
	// "operator-ns" is not a recognized ODH/RHOAI install namespace, so the workload
	// should stay in the custom resource's own namespace.
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "operator-ns"}

	deployment, err := reconciler.createDeployment(context.Background(), cr, utils.CABundleInitContainerConfig{}, nil)
	require.NoError(t, err)
	require.Equal(t, "test-ns", deployment.Namespace)
	require.Equal(t, "nemo-guardrails", deployment.Name)
	require.Equal(t, "nemo-guardrails", deployment.Spec.Selector.MatchLabels["app"])
	require.NotEmpty(t, deployment.OwnerReferences)
	require.Equal(t, "cr-uid", deployment.Labels[utils.OwnerUIDLabel])

	source := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(userConfig), source))
	require.Equal(t, "true", source.Labels["nemo-guardrails-config"])
}

func TestCreateDeploymentCentralizesIntoPlatformInfraNamespaceInAIGatewayMode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nemo-guardrails",
			Namespace: "test-ns",
			UID:       "cr-uid",
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "nemo-config",
				ConfigMaps: []string{"nemo-config"},
			}},
			AIGatewayMode: true,
		},
	}
	operatorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.ConfigMap, Namespace: "redhat-ods-applications"},
		Data:       map[string]string{nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails:test"},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "test-ns"},
		Data:       map[string]string{"config.yaml": "models: []"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(operatorConfig, userConfig).Build()
	// The controller runs in the known RHOAI install namespace so the workload
	// should be centralized into the shared AI Gateway infra namespace.
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "redhat-ods-applications"}

	deployment, err := reconciler.createDeployment(context.Background(), cr, utils.CABundleInitContainerConfig{}, nil)
	require.NoError(t, err)
	require.Equal(t, "redhat-ai-gateway-infra", deployment.Namespace)
	require.Equal(t, "test-ns-nemo-guardrails", deployment.Name)
	require.Equal(t, "test-ns-nemo-guardrails", deployment.Spec.Selector.MatchLabels["app"])
	require.Equal(t, "test-ns-nemo-guardrails", deployment.Spec.Template.Labels["app"])
	require.Empty(t, deployment.OwnerReferences)
	require.Equal(t, "cr-uid", deployment.Labels[utils.OwnerUIDLabel])

	copied := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "test-ns-nemo-guardrails-nemo-config", Namespace: "redhat-ai-gateway-infra"}, copied))
	require.Equal(t, "models: []", copied.Data["config.yaml"])

	source := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(userConfig), source))
	require.Equal(t, "true", source.Labels["nemo-guardrails-config"])
}

func TestCreateDeploymentRewritesEnvValueFromRefsForInfraNamespace(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "test-ns", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "settings",
				ConfigMaps: []string{"env-settings"},
			}},
			Env: []corev1.EnvVar{
				{
					Name: "SECRET_TOKEN",
					ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "credentials"},
						Key:                  "token",
					}},
				},
				{
					Name: "CONFIG_ENDPOINT",
					ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "env-settings"},
						Key:                  "endpoint",
					}},
				},
			},
			AIGatewayMode: true,
		},
	}
	operatorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.ConfigMap, Namespace: "redhat-ods-applications"},
		Data:       map[string]string{nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails:test"},
	}
	envConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "env-settings", Namespace: "test-ns"},
		Data:       map[string]string{"endpoint": "https://example.test"},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "test-ns"},
		Data:       map[string][]byte{"token": []byte("secret-token")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(operatorConfig, envConfig, secret).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "redhat-ods-applications"}
	targetNamespace := "redhat-ai-gateway-infra"

	// Reconciliation copies the referenced Secret before it builds the Deployment.
	require.NoError(t, reconciler.ensureReferencedSecretsInNamespace(ctx, cr, targetNamespace))
	deployment, err := reconciler.createDeployment(ctx, cr, utils.CABundleInitContainerConfig{}, nil)
	require.NoError(t, err)
	require.Equal(t, targetNamespace, deployment.Namespace)
	require.Equal(t, "test-ns-nemo-guardrails", deployment.Name)
	require.NoError(t, c.Create(ctx, deployment))

	created := &appsv1.Deployment{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: targetNamespace}, created))
	container := created.Spec.Template.Spec.Containers[0]
	envByName := make(map[string]corev1.EnvVar, len(container.Env))
	for _, variable := range container.Env {
		envByName[variable.Name] = variable
	}
	secretEnv := envByName["SECRET_TOKEN"]
	require.NotNil(t, secretEnv.ValueFrom)
	require.Equal(t, "test-ns-nemo-guardrails-credentials", secretEnv.ValueFrom.SecretKeyRef.Name)
	require.Equal(t, "token", secretEnv.ValueFrom.SecretKeyRef.Key)
	configEnv := envByName["CONFIG_ENDPOINT"]
	require.NotNil(t, configEnv.ValueFrom)
	require.Equal(t, "test-ns-nemo-guardrails-env-settings", configEnv.ValueFrom.ConfigMapKeyRef.Name)
	require.Equal(t, "endpoint", configEnv.ValueFrom.ConfigMapKeyRef.Key)

	copiedSecret := &corev1.Secret{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-ns-nemo-guardrails-credentials", Namespace: targetNamespace}, copiedSecret))
	require.Equal(t, []byte("secret-token"), copiedSecret.Data["token"])
	copiedConfig := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-ns-nemo-guardrails-env-settings", Namespace: targetNamespace}, copiedConfig))
	require.Equal(t, "https://example.test", copiedConfig.Data["endpoint"])
}

func TestCreateDeploymentDoesNotCentralizeIntoPlatformInfraNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nemo-guardrails",
			Namespace: "test-ns",
			UID:       "cr-uid",
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "nemo-config",
				ConfigMaps: []string{"nemo-config"},
			}},
			AIGatewayMode: false,
		},
	}
	operatorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.ConfigMap, Namespace: "redhat-ods-applications"},
		Data:       map[string]string{nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails:test"},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "test-ns"},
		Data:       map[string]string{"config.yaml": "models: []"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(operatorConfig, userConfig).Build()
	// The controller runs in the known RHOAI install namespace so the workload
	// should be centralized into the shared AI Gateway infra namespace.
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "redhat-ods-applications"}

	deployment, err := reconciler.createDeployment(context.Background(), cr, utils.CABundleInitContainerConfig{}, nil)
	require.NoError(t, err)
	require.Equal(t, "test-ns", deployment.Namespace)
	require.Equal(t, "nemo-guardrails", deployment.Name)
	require.Equal(t, "nemo-guardrails", deployment.Spec.Selector.MatchLabels["app"])
	require.Equal(t, "nemo-guardrails", deployment.Spec.Template.Labels["app"])
	require.Equal(t, types.UID("cr-uid"), deployment.OwnerReferences[0].UID)
	require.Equal(t, "cr-uid", deployment.Labels[utils.OwnerUIDLabel])

	copied := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "nemo-config", Namespace: "test-ns"}, copied))
	require.Equal(t, "models: []", copied.Data["config.yaml"])

	source := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(userConfig), source))
	require.Equal(t, "true", source.Labels["nemo-guardrails-config"])
}

func TestEnsureConfigMapDoesNotReplaceUnownedConfigMap(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
	}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-nemo-config", Namespace: "models"},
		Data:       map[string]string{"config.yaml": "keep: me"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	_, err := reconciler.ensureConfigMapInNamespace(context.Background(), cr, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "control-plane"},
		Data:       map[string]string{"config.yaml": "overwrite"},
	}, "models")
	require.Error(t, err)

	got := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(existing), got))
	require.Equal(t, "keep: me", got.Data["config.yaml"])
	require.Empty(t, got.Labels)
}

func TestCopiedConfigMapsKeepBinaryData(t *testing.T) {
	const operatorNamespace = "redhat-ods-applications"
	const targetNamespace = "redhat-ai-gateway-infra"

	for _, tc := range []struct {
		name            string
		configName      string
		sourceNamespace string
	}{
		{name: "user config", configName: "nemo-config", sourceNamespace: "test-ns"},
		{name: "operator default config", configName: nemoGuardrailsDefaultConfigPrefix + "test", sourceNamespace: operatorNamespace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
			cr := &nemoguardrailsv1alpha1.NemoGuardrails{
				ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "test-ns", UID: "cr-uid"},
				Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
					NemoConfigs:   []nemoguardrailsv1alpha1.NemoConfig{{Name: "settings", ConfigMaps: []string{tc.configName}}},
					AIGatewayMode: true,
				},
			}
			source := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tc.configName, Namespace: tc.sourceNamespace},
				Data:       map[string]string{"config.yaml": "models: []"},
				BinaryData: map[string][]byte{"model.bin": {0xff, 0x00}, "extra.bin": {0xfe}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source).Build()
			reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: operatorNamespace}
			require.Equal(t, targetNamespace, reconciler.workloadNamespace(cr))

			// mount reconciles the copy and returns it with the rollout hash.
			mount := func() (*corev1.ConfigMap, string) {
				deployment := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "nemo"}}},
				}}}
				require.NoError(t, reconciler.mountNemoConfigs(ctx, cr, deployment))
				copied := &corev1.ConfigMap{}
				name := deployment.Spec.Template.Spec.Volumes[0].ConfigMap.Name
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: name, Namespace: targetNamespace}, copied))
				return copied, deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"]
			}
			updateSource := func(change func(*corev1.ConfigMap)) {
				current := &corev1.ConfigMap{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), current))
				change(current)
				require.NoError(t, c.Update(ctx, current))
			}

			copied, hash := mount()
			require.Equal(t, source.Data, copied.Data)
			require.Equal(t, source.BinaryData, copied.BinaryData)
			hashes := map[string]bool{hash: true}

			_, unchangedHash := mount()
			require.Equal(t, hash, unchangedHash)

			for _, change := range []func(*corev1.ConfigMap){
				func(cm *corev1.ConfigMap) { cm.BinaryData["model.bin"] = []byte{0xff, 0x01} },
				func(cm *corev1.ConfigMap) { cm.BinaryData["new.bin"] = []byte{0xfd} },
				func(cm *corev1.ConfigMap) { delete(cm.BinaryData, "extra.bin") },
				func(cm *corev1.ConfigMap) { cm.BinaryData = nil },
			} {
				updateSource(change)
				expected := &corev1.ConfigMap{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), expected))

				copied, hash = mount()
				require.Equal(t, expected.Data, copied.Data)
				require.Equal(t, expected.BinaryData, copied.BinaryData)
				require.NotContains(t, hashes, hash)
				hashes[hash] = true
			}
		})
	}
}

func TestHashConfigMapSeparatesFields(t *testing.T) {
	sum := func(name string, configMap *corev1.ConfigMap) string {
		hasher := sha256.New()
		hashConfigMap(hasher, name, configMap)
		return fmt.Sprintf("%x", hasher.Sum(nil))
	}

	hashes := map[string]int{}
	for i, input := range []struct {
		name      string
		configMap *corev1.ConfigMap
	}{
		{name: "config", configMap: &corev1.ConfigMap{Data: map[string]string{"ab": "c"}}},
		{name: "config", configMap: &corev1.ConfigMap{Data: map[string]string{"a": "bc"}}},
		{name: "configa", configMap: &corev1.ConfigMap{Data: map[string]string{"b": "c"}}},
		{name: "config", configMap: &corev1.ConfigMap{BinaryData: map[string][]byte{"ab": []byte("c")}}},
		{name: "config", configMap: &corev1.ConfigMap{Data: map[string]string{"a": "", "b": "c"}}},
	} {
		hash := sum(input.name, input.configMap)
		require.NotContains(t, hashes, hash, "inputs %d and %d have the same hash", i, hashes[hash])
		hashes[hash] = i
	}
}

func TestIsWorkloadNamespaceReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	allowed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "models",
		Labels: map[string]string{WorkloadNamespaceLabel: WorkloadNamespaceLabelValue},
	}}
	denied := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allowed, denied).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	ready, err := reconciler.isWorkloadNamespaceReady(context.Background(), "models")
	require.NoError(t, err)
	require.True(t, ready)

	ready, err = reconciler.isWorkloadNamespaceReady(context.Background(), "other")
	require.NoError(t, err)
	require.False(t, ready, "namespace without label should not be ready")

	ready, err = reconciler.isWorkloadNamespaceReady(context.Background(), "missing")
	require.NoError(t, err)
	require.False(t, ready, "non-existent namespace should not be ready")
}

func TestReleasePreviousWorkloadKeepsOldNamespaceOnCollision(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	expose := true
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid",
			Annotations: map[string]string{"security.opendatahub.io/enable-auth": "true"},
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{ExposeRoute: &expose},
		Status: nemoguardrailsv1alpha1.NemoGuardrailStatus{
			WorkloadNamespace: "old",
		},
	}
	current := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "nemo-guardrails", Namespace: "old",
		Labels: map[string]string{utils.OwnerUIDLabel: string(cr.UID)},
	}}
	collision := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "models"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
	}
	unownedAccount := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-serviceaccount", Namespace: "models"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, collision, unownedAccount).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.Error(t, reconciler.releasePreviousWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(current), &appsv1.Deployment{}))
	got := &appsv1.Deployment{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(collision), got))
	require.Equal(t, int32(3), *got.Spec.Replicas)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(unownedAccount), &corev1.ServiceAccount{}))
}

func TestReleasePreviousWorkloadKeepsOldNamespaceOnConfigMapCollision(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	defaultName := nemoGuardrailsDefaultConfigPrefix + "-rails"
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "nemo-config",
				ConfigMaps: []string{"nemo-config", defaultName},
			}},
			CABundleConfig: &common.CABundleConfig{ConfigMapName: "user-ca", ConfigMapNamespace: "control-plane"},
		},
		Status: nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	current := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "nemo-guardrails", Namespace: "old",
		Labels: map[string]string{utils.OwnerUIDLabel: string(cr.UID)},
	}}
	userCopy := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-nemo-config", Namespace: "models"},
		Data:       map[string]string{"config.yaml": "keep: me"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, userCopy, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "user-ca", Namespace: "control-plane"},
		Data:       map[string]string{"ca.crt": "source"},
	}).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "operator-ns"}

	require.Error(t, reconciler.releasePreviousWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(current), &appsv1.Deployment{}))
	got := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(userCopy), got))
	require.Equal(t, "keep: me", got.Data["config.yaml"])
	require.Empty(t, got.Labels)
}

func TestReleasePreviousWorkloadKeepsOldNamespaceOnSecretCollision(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			Env: []corev1.EnvVar{{
				Name: "API_TOKEN",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "nemo-api-token"},
				}},
			}},
		},
		Status: nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	current := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "nemo-guardrails", Namespace: "old",
		Labels: map[string]string{utils.OwnerUIDLabel: string(cr.UID)},
	}}
	collision := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-nemo-api-token", Namespace: "models"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, collision).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.Error(t, reconciler.releasePreviousWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(current), &appsv1.Deployment{}))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(collision), &corev1.Secret{}))
}

func TestReleaseReadyWorkloadKeepsPreviousUntilReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	previous := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "old", Labels: owned}}
	pending := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "models", Labels: owned}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, pending).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.releaseReadyWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(previous), &appsv1.Deployment{}))
}

func TestReleaseReadyWorkloadRemovesPreviousWhenReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	previous := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "old", Labels: owned}}
	current := readyDeployment("control-plane-nemo-guardrails", "models", owned)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, current).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.releaseReadyWorkload(context.Background(), cr, "models"))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(previous), &appsv1.Deployment{})))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(current), &appsv1.Deployment{}))
}

func TestReleaseReadyWorkloadKeepsPreviousUntilRouteAdmitted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	expose := true
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec:       nemoguardrailsv1alpha1.NemoGuardrailsSpec{ExposeRoute: &expose},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	previous := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "old", Labels: owned}}
	current := readyDeployment("control-plane-nemo-guardrails", "models", owned)
	pendingRoute := &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "models"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, current, pendingRoute).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.releaseReadyWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(previous), &appsv1.Deployment{}))
}

func TestReleaseReadyWorkloadRemovesPreviousWhenRouteAdmitted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	expose := true
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec:       nemoguardrailsv1alpha1.NemoGuardrailsSpec{ExposeRoute: &expose},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	previous := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "old", Labels: owned}}
	current := readyDeployment("control-plane-nemo-guardrails", "models", owned)
	admitted := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "models"},
		Status: routev1.RouteStatus{Ingress: []routev1.RouteIngress{{
			Conditions: []routev1.RouteIngressCondition{{
				Type:   routev1.RouteAdmitted,
				Status: corev1.ConditionTrue,
			}},
		}}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, current, admitted).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.releaseReadyWorkload(context.Background(), cr, "models"))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(previous), &appsv1.Deployment{})))
}

func TestReleaseReadyWorkloadKeepsPreviousOnDeadline(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "old"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	previous := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "old", Labels: owned}}
	stuck := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "models", Labels: owned},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
			Type:    appsv1.DeploymentProgressing,
			Reason:  "ProgressDeadlineExceeded",
			Message: "timed out",
		}}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previous, stuck).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.releaseReadyWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(previous), &appsv1.Deployment{}))
}

func TestEnsureDefaultConfigMapUsesShortName(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	sourceName := nemoGuardrailsDefaultConfigPrefix + "-pii"
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
	}
	source := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: "control-plane"},
		Data:       map[string]string{"config.yml": "rails"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	copied, err := reconciler.ensureConfigMapInNamespace(context.Background(), cr, source, "redhat-ai-gateway-infra")
	require.NoError(t, err)
	require.Equal(t, "control-plane-nemo-guardrails-default-pii", copied.Name)
	require.Equal(t, "redhat-ai-gateway-infra", copied.Namespace)
}

func TestDefaultConfigCopyNameKeepsDefaultSuffix(t *testing.T) {
	source := nemoGuardrailsDefaultConfigPrefix + "-pii"
	require.Equal(t, "control-plane-nemo-guardrails-default-pii", defaultConfigCopyName("control-plane", "nemo-guardrails", source, "redhat-ai-gateway-infra"))
	require.Equal(t, "nemo-guardrails-"+source, defaultConfigCopyName("control-plane", "nemo-guardrails", source, "control-plane"))

	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				ConfigMaps: []string{source},
			}},
			AIGatewayMode: true,
		},
	}
	legacy := legacyCopiedConfigMapNames(cr, "redhat-ai-gateway-infra")
	require.Contains(t, legacy, dns1123Name("control-plane-nemo-guardrails-"+source))
	require.NotContains(t, legacy, "control-plane-nemo-guardrails-default-pii")
}

func TestCopiedConfigMapNamesSkipInPlaceConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	defaultName := nemoGuardrailsDefaultConfigPrefix + "-rails"
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "models", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "local",
				ConfigMaps: []string{"local-config", defaultName},
			}},
			AIGatewayMode: true,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: defaultName, Namespace: "operator-ns"},
	}).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "operator-ns"}

	names, err := reconciler.copiedConfigMapNames(context.Background(), cr, "models")
	require.NoError(t, err)
	require.Equal(t, []string{"nemo-guardrails-" + defaultName}, names)
}

func TestRejectUnownedServiceAccount(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid",
			Annotations: map[string]string{"security.opendatahub.io/enable-auth": "true"},
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-serviceaccount", Namespace: "models"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(account).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.Error(t, reconciler.rejectUnownedWorkload(context.Background(), cr, "models"))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(account), &corev1.ServiceAccount{}))
}

func TestRequireOwnedOrAbsentLeavesUnownedDeployment(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
	}
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "models"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
	}
	owned := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "nemo-guardrails", Namespace: "models",
		Labels: map[string]string{utils.OwnerUIDLabel: string(cr.UID)},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing, owned).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	err := reconciler.requireOwnedOrAbsent(context.Background(), cr, "Deployment", &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "models"}})
	require.Error(t, err)
	require.NoError(t, reconciler.requireOwnedOrAbsent(context.Background(), cr, "Service", &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "models"}}))
	require.NoError(t, reconciler.requireOwnedOrAbsent(context.Background(), cr, "Route", &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "models"}}))

	got := &appsv1.Deployment{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(existing), got))
	require.Equal(t, int32(3), *got.Spec.Replicas)
}

func int32Ptr(v int32) *int32 { return &v }

func TestRetireUnscopedNamesRemovesLegacyObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
				Name:       "nemo-config",
				ConfigMaps: []string{"nemo-config"},
			}},
			AIGatewayMode: true,
			Env: []corev1.EnvVar{{
				Name: "API_TOKEN",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "nemo-api-token"},
				}},
			}},
		},
		Status: nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "redhat-ai-gateway-infra"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	currentDeployment := readyDeployment("control-plane-nemo-guardrails", "redhat-ai-gateway-infra", owned)
	currentRoute := &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	legacyDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	legacyRoute := &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	legacySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "nemo-api-token", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	legacyConfig := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	legacyAdmin := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails-rbac-proxy-admin-config", Namespace: "control-plane", Labels: owned}}
	copiedSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails-nemo-api-token", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	unownedService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		currentDeployment, currentRoute, legacyDeployment, legacyRoute,
		legacySecret, legacyConfig, legacyAdmin, copiedSecret, unownedService,
	).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.retireUnscopedNames(context.Background(), cr, "redhat-ai-gateway-infra"))

	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(currentDeployment), &appsv1.Deployment{}))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(currentRoute), &routev1.Route{}))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(copiedSecret), &corev1.Secret{}))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(unownedService), &corev1.Service{}))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(legacyDeployment), &appsv1.Deployment{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(legacyRoute), &routev1.Route{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(legacySecret), &corev1.Secret{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(legacyConfig), &corev1.ConfigMap{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(legacyAdmin), &corev1.ConfigMap{})))
}

func TestRetireUnscopedNamesKeepsUnscopedUntilReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}

	t.Run("current deployment absent", func(t *testing.T) {
		legacy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build()
		reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

		require.NoError(t, reconciler.retireUnscopedNames(context.Background(), cr, "redhat-ai-gateway-infra"))
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(legacy), &appsv1.Deployment{}))
	})

	t.Run("current deployment not ready", func(t *testing.T) {
		legacy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
		pending := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy, pending).Build()
		reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

		require.NoError(t, reconciler.retireUnscopedNames(context.Background(), cr, "redhat-ai-gateway-infra"))
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(legacy), &appsv1.Deployment{}))
	})

	t.Run("progress deadline", func(t *testing.T) {
		legacy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
		stuck := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "control-plane-nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned},
			Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
				Type:    appsv1.DeploymentProgressing,
				Reason:  "ProgressDeadlineExceeded",
				Message: "timed out",
			}}},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy, stuck).Build()
		reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

		require.NoError(t, reconciler.retireUnscopedNames(context.Background(), cr, "redhat-ai-gateway-infra"))
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(legacy), &appsv1.Deployment{}))
	})
}

func readyDeployment(name, namespace string, labels map[string]string) *appsv1.Deployment {
	copied := map[string]string{}
	for key, value := range labels {
		copied[key] = value
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: copied},
		Status: appsv1.DeploymentStatus{
			UpdatedReplicas:   1,
			Replicas:          1,
			AvailableReplicas: 1,
		},
	}
}

func TestReconcileDeletionDuringMigrationRemovesInfraObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	now := metav1.Now()
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nemo-guardrails", Namespace: "tenant", UID: "cr-uid",
			Finalizers:        []string{finalizerName},
			DeletionTimestamp: &now,
		},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
		Status: nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: "tenant"},
	}
	owned := map[string]string{utils.OwnerUIDLabel: string(cr.UID)}
	oldDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "tenant", Labels: owned}}
	infraDeployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "tenant-nemo-guardrails", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	infraSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tenant-nemo-guardrails-api-token", Namespace: "redhat-ai-gateway-infra", Labels: owned}}
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "someone-else", Namespace: "redhat-ai-gateway-infra"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, oldDeployment, infraDeployment, infraSecret, other).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "redhat-ods-applications"}

	_, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}})
	require.NoError(t, err)

	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(cr), &nemoguardrailsv1alpha1.NemoGuardrails{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(oldDeployment), &appsv1.Deployment{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(infraDeployment), &appsv1.Deployment{})))
	require.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(infraSecret), &corev1.Secret{})))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(other), &appsv1.Deployment{}))
}

func TestDeleteOwnedInNamespaceLeavesOtherObjects(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	// The shared NetworkPolicy helpers resolve the owner GVK from the scheme.
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-guardrails", Namespace: "control-plane", UID: "cr-uid"},
		Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
			AIGatewayMode: true,
		},
	}
	legacy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "nemo-guardrails", Namespace: "old",
		OwnerReferences: []metav1.OwnerReference{{UID: cr.UID}},
	}}
	labeled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "copied", Namespace: "old",
		Labels: map[string]string{utils.OwnerUIDLabel: string(cr.UID)},
	}}
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "someone-else", Namespace: "old"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy, labeled, other).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}

	require.NoError(t, reconciler.deleteOwnedInNamespace(context.Background(), cr, "old"))

	require.Error(t, c.Get(context.Background(), client.ObjectKeyFromObject(legacy), &appsv1.Deployment{}))
	require.Error(t, c.Get(context.Background(), client.ObjectKeyFromObject(labeled), &corev1.ConfigMap{}))
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(other), &appsv1.Deployment{}))
}

func TestCreateDeploymentProxyTLSValidationGatedOnAuthProxy(t *testing.T) {
	// An invalid proxy TLS profile must only block workloads that render
	// the kube-rbac-proxy sidecars; proxy-free workloads reconcile.
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))

	newCR := func(authAnnotation bool) *nemoguardrailsv1alpha1.NemoGuardrails {
		cr := &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nemo-guardrails",
				Namespace: "test-ns",
				UID:       "cr-uid",
			},
			Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
				NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{
					Name:       "nemo-config",
					ConfigMaps: []string{"nemo-config"},
				}},
			},
		}
		if authAnnotation {
			cr.Annotations = map[string]string{constants.AuthAnnotationKey: "true"}
		}
		return cr
	}
	operatorConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.ConfigMap, Namespace: "operator-ns"},
		Data:       map[string]string{nemoGuardrailsImageKey: "quay.io/trustyai/nemo-guardrails:test"},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nemo-config", Namespace: "test-ns"},
		Data:       map[string]string{"config.yaml": "models: []"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(operatorConfig, userConfig).Build()
	reconciler := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "operator-ns"}

	previous, previousErr := pkgtls.CurrentProxyTLSArguments(), pkgtls.CurrentProxyTLSArgumentsError()
	t.Cleanup(func() { pkgtls.SetProxyTLSArguments(previous, previousErr) })
	pkgtls.SetProxyTLSArguments(pkgtls.ProxyTLSArguments{}, errors.New("cannot serve HTTP/2"))

	deployment, err := reconciler.createDeployment(context.Background(), newCR(false), utils.CABundleInitContainerConfig{}, nil)
	require.NoError(t, err, "proxy-free workload must not be blocked by the proxy TLS error")
	require.NotEmpty(t, deployment.Name)

	_, err = reconciler.createDeployment(context.Background(), newCR(true), utils.CABundleInitContainerConfig{}, nil)
	require.ErrorContains(t, err, "cannot be applied to the kube-rbac-proxy sidecars")
}

// recordingDeleteClient records the kind of every Delete. Final state alone cannot
// distinguish a cleanup that removes the policy first from one that removes it last.
type recordingDeleteClient struct {
	client.Client
	deleted []string
}

func (c *recordingDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.deleted = append(c.deleted, reflect.TypeOf(obj).Elem().Name())
	return c.Client.Delete(ctx, obj, opts...)
}

func TestDeleteOwnedInNamespaceRemovesWorkloadBeforeNetworkPolicy(t *testing.T) {
	ctx := context.Background()
	scheme, owner := nemoNetworkPolicyFixtureInAIGatewayMode(t)
	inner := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner).Build()
	recorder := &recordingDeleteClient{Client: inner}
	reconciler := &NemoGuardrailsReconciler{Client: recorder, Scheme: scheme, Namespace: testNemoControllerNS}

	if err := reconciler.reconcileNetworkPolicy(ctx, owner, testNemoInfraNamespace); err != nil {
		t.Fatalf("reconcileNetworkPolicy() error = %v", err)
	}
	desired, err := buildNemoGuardrailsNetworkPolicy(owner, testNemoInfraNamespace)
	if err != nil {
		t.Fatal(err)
	}
	// The fake client runs no API server: pin the UID cleanup needs, and place the
	// workload Deployment the policy protects.
	policy := &networkingv1.NetworkPolicy{}
	if err := inner.Get(ctx, client.ObjectKeyFromObject(desired.Policy), policy); err != nil {
		t.Fatal(err)
	}
	policy.UID = types.UID("nemo-policy-uid")
	if err := inner.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}
	deployment := nemoNetworkPolicyDeploymentFixture(owner, testNemoInfraNamespace)
	if err := utils.SetOwnerReference(owner, deployment, scheme); err != nil {
		t.Fatal(err)
	}
	if err := inner.Create(ctx, deployment); err != nil {
		t.Fatal(err)
	}

	recorder.deleted = nil
	if err := reconciler.deleteOwnedInNamespace(ctx, owner, testNemoInfraNamespace); err != nil {
		t.Fatalf("deleteOwnedInNamespace() error = %v", err)
	}
	indexOf := func(kind string) int {
		for i, recorded := range recorder.deleted {
			if recorded == kind {
				return i
			}
		}
		return -1
	}
	workload, policyIndex := indexOf("Deployment"), indexOf("NetworkPolicy")
	if workload < 0 || policyIndex < 0 {
		t.Fatalf("cleanup deletes = %v, want both the Deployment and the NetworkPolicy", recorder.deleted)
	}
	if policyIndex < workload {
		t.Fatalf("cleanup deletes = %v, want the NetworkPolicy removed after the workload it protects", recorder.deleted)
	}
}
