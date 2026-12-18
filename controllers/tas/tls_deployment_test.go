package tas

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTASTLSDeploymentUpgradeAndPolicyRefresh(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	owner.Spec.Storage.Format = STORAGE_DATABASE
	owner.Spec.Storage.DatabaseConfigurations = "db"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage)).Build()
	r := &TrustyAIServiceReconciler{Client: c, Scheme: scheme, Namespace: operatorNamespace, EventRecorder: record.NewFakeRecorder(100)}
	previous := pkgtls.CurrentProxyTLSArguments()
	defer pkgtls.SetProxyTLSArguments(previous, nil)
	legacy, err := r.createDeploymentObject(ctx, owner, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	// Model an existing native-TLS deployment, including user-owned settings.
	legacy.Spec.Template.Spec.Containers = legacy.Spec.Template.Spec.Containers[:2]
	app := serviceContainer(legacy)
	app.VolumeMounts = append(app.VolumeMounts, corev1.VolumeMount{Name: owner.Name + "-internal", MountPath: "/etc/tls/internal"})
	app.Env = []corev1.EnvVar{{Name: "KEEP_ALIVE", Value: "99"}, {Name: "TLS_REQUIRED", Value: "true"}, {Name: "TLS_CURVES", Value: "unsupported"}}
	app.Image = "custom-service:keep"
	legacy.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = "keep"
	legacy.Spec.Template.Spec.Containers[1].Args = []string{"--tls-min-version=VersionTLS12"}
	if err := c.Create(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	selector := legacy.Spec.Selector.DeepCopy()

	for _, adherence := range []string{pkgtls.TLSAdherenceStrictAllComponents, pkgtls.TLSAdherenceLegacyAdheringComponentsOnly, "", "FutureStrict"} {
		t.Run(adherence, func(t *testing.T) {
			profile := &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType}
			var groups []string
			if adherence == "FutureStrict" {
				profile = &configv1.TLSSecurityProfile{Type: configv1.TLSProfileCustomType, Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{MinTLSVersion: configv1.VersionTLS12, Ciphers: []string{"ECDHE-RSA-AES128-GCM-SHA256"}}}}
				groups = []string{"secp256r1", "secp384r1"}
			}
			args, err := pkgtls.ResolveProxyTLSArguments(profile, adherence, groups, false)
			if err != nil {
				t.Fatal(err)
			}
			pkgtls.SetProxyTLSArguments(args, nil)
			if err := r.ensureDeployment(ctx, owner, CustomCertificatesBundle{}, false); err != nil {
				t.Fatal(err)
			}
			current := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(owner), current); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(current.Spec.Selector, selector) || current.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] != "keep" {
				t.Fatal("TLS refresh changed selector or user annotations")
			}
			app := serviceContainer(current)
			if app.Image != "custom-service:keep" {
				t.Fatal("TLS refresh replaced user service image")
			}
			env := map[string]string{}
			for _, e := range app.Env {
				env[e.Name] = e.Value
			}
			if env["KEEP_ALIVE"] != "99" || env["TLS_REQUIRED"] != "false" || env["TLS_POLICY"] != "system" || env["TLS_CURVES"] != "" || env["TLS_CERT_FILE"] != "/var/run/trustyai/no-native-tls/tls.crt" || env["TLS_KEY_FILE"] != "/var/run/trustyai/no-native-tls/tls.key" || env["HTTP_PORT"] != "8081" || env["HEALTH_PORT"] != "8080" {
				t.Fatalf("wrong application policy: %#v", env)
			}
			if _, ok := env["SSL_PORT"]; ok {
				t.Fatal("SSL_PORT must be stripped; sidecars terminate TLS")
			}
			for _, mount := range app.VolumeMounts {
				if mount.Name == owner.Name+"-internal" || mount.MountPath == "/etc/tls/internal" {
					t.Fatal("application must not mount the internal Service certificate")
				}
			}
			if app.ReadinessProbe == nil || app.ReadinessProbe.HTTPGet == nil || app.ReadinessProbe.HTTPGet.Port.IntVal != 8080 || app.ReadinessProbe.HTTPGet.Path != "/q/health/ready" {
				t.Fatalf("expected httpGet readiness probe on :8080, got %#v", app.ReadinessProbe)
			}
			if len(current.Spec.Template.Spec.Containers) != 3 {
				t.Fatal("missing internal terminator")
			}
			for _, proxy := range current.Spec.Template.Spec.Containers[1:] {
				for _, arg := range args.Args {
					if !slices.Contains(proxy.Args, arg) {
						t.Fatalf("%s missing %s", proxy.Name, arg)
					}
				}
				if proxy.Name == "internal-tls-proxy" {
					if !slices.Contains(proxy.Args, "--upstream=http://127.0.0.1:8081/") || !slices.Contains(proxy.Args, "--ignore-paths=/,/consumer/kserve/v2,/q/health/live,/q/health/ready") {
						t.Fatal("internal proxy changed consumer/auth boundary")
					}
					if len(proxy.VolumeMounts) != 2 || proxy.VolumeMounts[0].Name != owner.Name+"-internal" || !proxy.VolumeMounts[0].ReadOnly {
						t.Fatal("internal proxy must use the internal Service certificate")
					}
				} else {
					for _, arg := range proxy.Args {
						if strings.HasPrefix(arg, "--ignore-paths") {
							t.Fatal("external API authentication bypass")
						}
					}
				}
			}
			// Reconcile again: even API-defaulted probe settings must not churn pods.
			current.Spec.Template.Spec.Containers[2].ReadinessProbe.TimeoutSeconds = 1
			current.Spec.Template.Spec.Containers[2].ReadinessProbe.SuccessThreshold = 1
			if err := c.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
			version := current.ResourceVersion
			if err := r.ensureDeployment(ctx, owner, CustomCertificatesBundle{}, false); err != nil {
				t.Fatal(err)
			}
			after := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(owner), after); err != nil {
				t.Fatal(err)
			}
			if after.ResourceVersion != version {
				t.Fatal("unchanged/defaulted TLS configuration caused another update")
			}
		})
	}
}

func TestTASTLSDeploymentRejectsForeignOwner(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	current := &appsv1.Deployment{}
	current.Name, current.Namespace = owner.Name, owner.Namespace
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current).Build()
	r := &TrustyAIServiceReconciler{Client: c, Scheme: scheme}
	if err := r.ensureTASTLSDeployment(ctx, owner, current, current.DeepCopy(), false); err == nil {
		t.Fatal("unowned Deployment must not be changed")
	}
}

func tasTLSDeploymentReconciler(t *testing.T, scheme *runtime.Scheme) *TrustyAIServiceReconciler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		createConfigMap(operatorNamespace, testKubeRBACProxyImage, testTrustAIServiceImage),
	).Build()
	return &TrustyAIServiceReconciler{Client: c, Scheme: scheme, Namespace: operatorNamespace}
}

func TestApplyTASTLSDeploymentConvergesMetricsSchedule(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	owner.Spec.Storage.Format = STORAGE_DATABASE
	owner.Spec.Storage.DatabaseConfigurations = "db"
	owner.Spec.Metrics.Schedule = "5s"
	r := tasTLSDeploymentReconciler(t, scheme)
	desired, err := r.createDeploymentObject(ctx, owner, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	if got := foundEnvValue(serviceContainer(desired).Env, "SERVICE_METRICS_SCHEDULE"); got != "5s" {
		t.Fatalf("desired SERVICE_METRICS_SCHEDULE=%q want 5s", got)
	}
	current := desired.DeepCopy()
	app := serviceContainer(current)
	found := false
	for i := range app.Env {
		if app.Env[i].Name == "SERVICE_METRICS_SCHEDULE" {
			// Leftover from the incorrect integer-only conversion.
			app.Env[i].Value = "5"
			found = true
			break
		}
	}
	if !found {
		t.Fatal("desired render missing SERVICE_METRICS_SCHEDULE")
	}
	if err := applyTASTLSDeployment(current, desired, false); err != nil {
		t.Fatal(err)
	}
	if got := foundEnvValue(serviceContainer(current).Env, "SERVICE_METRICS_SCHEDULE"); got != "5s" {
		t.Fatalf("SERVICE_METRICS_SCHEDULE=%q want 5s", got)
	}
}

func TestApplyTASTLSDeploymentDefersScheduleDuringMigrationRemoval(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	owner.Spec.Storage.Format = STORAGE_DATABASE
	owner.Spec.Storage.DatabaseConfigurations = "db"
	owner.Spec.Storage.Folder = "/data"
	owner.Spec.Storage.Size = "1Gi"
	owner.Spec.Data.Filename = "data.json"
	owner.Spec.Data.Format = "CSV"
	owner.Spec.Metrics.Schedule = "5s"
	r := tasTLSDeploymentReconciler(t, scheme)
	migrating, err := r.createDeploymentObject(ctx, owner, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	finished := owner.DeepCopy()
	finished.Spec.Storage.Folder = ""
	finished.Spec.Data.Filename = ""
	finished.Spec.Metrics.Schedule = "10s"
	desired, err := r.createDeploymentObject(ctx, finished, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	if got := foundEnvValue(serviceContainer(desired).Env, "SERVICE_METRICS_SCHEDULE"); got != "10s" {
		t.Fatalf("desired schedule=%q want 10s", got)
	}
	current := migrating.DeepCopy()
	before := foundEnvValue(serviceContainer(current).Env, "SERVICE_METRICS_SCHEDULE")
	if err := applyTASTLSDeployment(current, desired, true); err != nil {
		t.Fatal(err)
	}
	app := serviceContainer(current)
	if got := foundEnvValue(app.Env, "SERVICE_METRICS_SCHEDULE"); got != before {
		t.Fatalf("deferred schedule rewrite changed %q to %q", before, got)
	}
	if app.StartupProbe == nil || !containerHasMigrationEnv(app) {
		t.Fatal("migration settings must remain while schedule convergence is deferred")
	}
}

func foundEnvValue(envs []corev1.EnvVar, name string) string {
	for _, env := range envs {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func TestApplyTASTLSDeploymentPreservesStartupProbeDuringDeferredMigration(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	owner.Spec.Storage.Format = STORAGE_DATABASE
	owner.Spec.Storage.DatabaseConfigurations = "db"
	owner.Spec.Storage.Folder = "/data"
	owner.Spec.Storage.Size = "1Gi"
	owner.Spec.Data.Filename = "data.json"
	owner.Spec.Data.Format = "CSV"
	r := tasTLSDeploymentReconciler(t, scheme)
	migrating, err := r.createDeploymentObject(ctx, owner, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	if serviceContainer(migrating).StartupProbe == nil || !containerHasMigrationEnv(serviceContainer(migrating)) {
		t.Fatal("fixture must be a migration Deployment")
	}
	finished := owner.DeepCopy()
	finished.Spec.Storage.Folder = ""
	finished.Spec.Data.Filename = ""
	desired, err := r.createDeploymentObject(ctx, finished, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	if serviceContainer(desired).StartupProbe != nil {
		t.Fatal("non-migration desired render must not set a startup probe")
	}
	current := migrating.DeepCopy()
	if err := applyTASTLSDeployment(current, desired, true); err != nil {
		t.Fatal(err)
	}
	app := serviceContainer(current)
	if app.StartupProbe == nil {
		t.Fatal("startup probe must stay while migration env is still present")
	}
	if !containerHasMigrationEnv(app) {
		t.Fatal("TLS patch must not strip migration env")
	}
}

func TestApplyTASTLSDeploymentClearsOrphanStartupProbe(t *testing.T) {
	ctx := context.Background()
	scheme, owner := tasNetworkPolicyFixture(t)
	owner.Spec.Storage.Format = STORAGE_DATABASE
	owner.Spec.Storage.DatabaseConfigurations = "db"
	r := tasTLSDeploymentReconciler(t, scheme)
	desired, err := r.createDeploymentObject(ctx, owner, testTrustAIServiceImage, CustomCertificatesBundle{})
	if err != nil {
		t.Fatal(err)
	}
	current := desired.DeepCopy()
	serviceContainer(current).StartupProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/q/health/live"}},
	}
	if err := applyTASTLSDeployment(current, desired, false); err != nil {
		t.Fatal(err)
	}
	if serviceContainer(current).StartupProbe != nil {
		t.Fatal("orphan startup probe without migration env must be cleared")
	}
}

func TestTASTLSMonitorUsesVerifiedExternalProxy(t *testing.T) {
	monitor, err := createLocalServiceMonitorObject(context.Background(), "test-namespace", "tas")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := monitor.Spec.Endpoints[0]
	if endpoint.Port != "https" || endpoint.Scheme != "https" || endpoint.TLSConfig == nil || endpoint.TLSConfig.ServerName == nil || *endpoint.TLSConfig.ServerName != "tas-tls.test-namespace.svc" || endpoint.TLSConfig.CA.ConfigMap == nil || endpoint.TLSConfig.CA.ConfigMap.Name != "tas-metrics-ca-bundle" || endpoint.TLSConfig.InsecureSkipVerify != nil && *endpoint.TLSConfig.InsecureSkipVerify {
		t.Fatalf("unverified metrics endpoint: %#v", endpoint)
	}
	if endpoint.BearerTokenSecret.Name != "tas-metrics-reader-token" {
		t.Fatal("metrics authentication was removed")
	}
}
