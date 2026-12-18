package tas

import (
	"context"
	"fmt"
	"reflect"

	trustyaiv1 "github.com/trustyai-explainability/trustyai-service-operator/api/tas/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ownedAppEnvNames are application-container env vars the TLS/topology
// patch converges on existing Deployments without a full re-render.
// SERVICE_METRICS_SCHEDULE is included so a bare integer leftover (e.g. "5"
// from an earlier incorrect conversion) is rewritten to a Python-accepted
// form such as "5s".
var ownedAppEnvNames = map[string]bool{
	"TLS_POLICY": true, "TLS_REQUIRED": true, "TLS_CERT_FILE": true,
	"TLS_KEY_FILE": true, "TLS_MIN_VERSION": true, "TLS_CIPHERS": true,
	"TLS_CURVES": true, "HTTP_PORT": true, "HEALTH_PORT": true,
	// SSL_PORT may linger on Deployments that previously mounted serving
	// certs; keep it in the owned set so upgrades strip it when absent.
	"SSL_PORT":                 true,
	"SERVICE_METRICS_SCHEDULE": true,
}

// ensureTASTLSDeployment upgrades old native-TLS pods and refreshes both proxies
// when the effective cluster policy changes. Changes to a PodTemplate roll pods;
// API-server defaulted fields must not cause a rollout on every reconciliation.
// When deferSchedule is true (migration removal deferred), SERVICE_METRICS_SCHEDULE
// is left unchanged so a schedule edit cannot restart the migrating pod.
func (r *TrustyAIServiceReconciler) ensureTASTLSDeployment(ctx context.Context, owner *trustyaiv1.TrustyAIService, current, desired *appsv1.Deployment, deferSchedule bool) error {
	if !metav1.IsControlledBy(current, owner) {
		return fmt.Errorf("refusing to change TLS on unowned Deployment %s/%s", current.Namespace, current.Name)
	}
	before := current.DeepCopy()
	if err := applyTASTLSDeployment(current, desired, deferSchedule); err != nil {
		return err
	}
	if reflect.DeepEqual(before.Spec.Template, current.Spec.Template) {
		return nil
	}
	return r.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func applyTASTLSDeployment(current, desired *appsv1.Deployment, deferSchedule bool) error {
	app, wantedApp := serviceContainer(current), serviceContainer(desired)
	if app == nil || wantedApp == nil {
		return fmt.Errorf("TAS service container missing while configuring TLS")
	}
	wanted := map[string]corev1.EnvVar{}
	for _, env := range wantedApp.Env {
		if ownedAppEnvNames[env.Name] {
			if deferSchedule && env.Name == "SERVICE_METRICS_SCHEDULE" {
				continue
			}
			wanted[env.Name] = env
		}
	}
	seen := map[string]bool{}
	envs := make([]corev1.EnvVar, 0, len(app.Env))
	for _, env := range app.Env {
		if deferSchedule && env.Name == "SERVICE_METRICS_SCHEDULE" {
			envs = append(envs, env)
			seen[env.Name] = true
			continue
		}
		if !ownedAppEnvNames[env.Name] {
			envs = append(envs, env)
			continue
		}
		if replacement, ok := wanted[env.Name]; ok && !seen[env.Name] {
			envs = append(envs, replacement)
			seen[env.Name] = true
		}
	}
	for _, env := range wantedApp.Env {
		if ownedAppEnvNames[env.Name] && !seen[env.Name] {
			if deferSchedule && env.Name == "SERVICE_METRICS_SCHEDULE" {
				continue
			}
			envs = append(envs, env)
			seen[env.Name] = true
		}
	}
	app.Env = envs
	// Only replace probes when they differ so a no-op reconcile does not churn.
	if !apiequality.Semantic.DeepEqual(app.ReadinessProbe, wantedApp.ReadinessProbe) {
		app.ReadinessProbe = wantedApp.ReadinessProbe.DeepCopy()
	}
	if !apiequality.Semantic.DeepEqual(app.LivenessProbe, wantedApp.LivenessProbe) {
		app.LivenessProbe = wantedApp.LivenessProbe.DeepCopy()
	}
	if wantedApp.StartupProbe != nil && !apiequality.Semantic.DeepEqual(app.StartupProbe, wantedApp.StartupProbe) {
		app.StartupProbe = wantedApp.StartupProbe.DeepCopy()
	} else if wantedApp.StartupProbe == nil && app.StartupProbe != nil {
		// ensureDeployment defers full migration removal until the rollout is
		// complete. Clearing the startup probe here would restart that pod
		// without the 30-minute migration window.
		if !containerHasMigrationEnv(app) {
			app.StartupProbe = nil
		}
	}
	ensureInternalCertMount(app, wantedApp, current.Name, desired.Name)

	for _, desiredProxy := range desired.Spec.Template.Spec.Containers {
		if desiredProxy.Name != KubeRBACProxyName && desiredProxy.Name != "internal-tls-proxy" {
			continue
		}
		found := false
		for i := range current.Spec.Template.Spec.Containers {
			proxy := &current.Spec.Template.Spec.Containers[i]
			if proxy.Name != desiredProxy.Name {
				continue
			}
			found = true
			if proxy.Name == KubeRBACProxyName {
				// The external proxy retains its existing certificates, image, resources
				// and probes; command-line TLS/auth settings are operator owned.
				proxy.Args = append([]string(nil), desiredProxy.Args...)
			} else if !apiequality.Semantic.DeepDerivative(desiredProxy, *proxy) {
				*proxy = *desiredProxy.DeepCopy()
			}
			break
		}
		if !found {
			current.Spec.Template.Spec.Containers = append(current.Spec.Template.Spec.Containers, *desiredProxy.DeepCopy())
		}
	}
	return nil
}

// ensureInternalCertMount strips a leftover app-container mount of the
// internal Service certificate. Sidecars own that secret; the Python app
// stays in plaintext mode with unmounted TLS_* paths.
func ensureInternalCertMount(app, wantedApp *corev1.Container, currentName, desiredName string) {
	var wanted *corev1.VolumeMount
	for i := range wantedApp.VolumeMounts {
		m := &wantedApp.VolumeMounts[i]
		if m.Name == desiredName+"-internal" && m.MountPath == "/etc/tls/internal" {
			wanted = m
			break
		}
	}
	if wanted == nil {
		mounts := app.VolumeMounts[:0]
		for _, mount := range app.VolumeMounts {
			if mount.Name == currentName+"-internal" || mount.MountPath == "/etc/tls/internal" {
				continue
			}
			mounts = append(mounts, mount)
		}
		app.VolumeMounts = mounts
		return
	}

	for i := range app.VolumeMounts {
		m := &app.VolumeMounts[i]
		if m.Name == currentName+"-internal" || m.MountPath == "/etc/tls/internal" {
			if m.Name != wanted.Name || m.MountPath != wanted.MountPath || m.ReadOnly != wanted.ReadOnly {
				*m = *wanted.DeepCopy()
			}
			return
		}
	}
	app.VolumeMounts = append(app.VolumeMounts, *wanted.DeepCopy())
}
