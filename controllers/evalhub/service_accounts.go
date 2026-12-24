package evalhub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

var dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// normalizeDNS1123LabelValue converts s into a DNS-1123 compatible string that is <= 63 chars.
// It preserves a human-readable prefix and appends a short stable hash to avoid collisions.
//
// This is intentionally stricter than the Kubernetes label value regex to ensure cross-tool
// compatibility (e.g. components that validate against DNS-1123).
func normalizeDNS1123LabelValue(s string) string {
	const maxLen = 63
	const hashLen = 10 // 40 bits of hash in hex; low collision risk for our use.

	raw := strings.ToLower(strings.TrimSpace(s))
	if raw == "" {
		return "x"
	}

	// Replace any invalid character with '-' and collapse runs of '-'.
	var b strings.Builder
	b.Grow(len(raw))
	lastDash := false
	for _, r := range raw {
		isAllowed := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if !isAllowed {
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
			continue
		}
		if r == '-' {
			if lastDash {
				continue
			}
			lastDash = true
			b.WriteByte('-')
			continue
		}
		lastDash = false
		b.WriteRune(r)
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		clean = "x"
	}

	// If already valid and within limit, return as-is.
	if len(clean) <= maxLen && dns1123LabelRe.MatchString(clean) {
		return clean
	}

	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])[:hashLen]

	// Keep as much prefix as possible while reserving "-<hash>".
	prefixMax := maxLen - 1 - hashLen
	prefix := clean
	if len(prefix) > prefixMax {
		prefix = prefix[:prefixMax]
		prefix = strings.Trim(prefix, "-")
		if prefix == "" {
			prefix = "x"
		}
	}

	out := prefix + "-" + h
	// Defensive: ensure output is valid.
	out = strings.Trim(out, "-")
	if len(out) > maxLen {
		out = out[:maxLen]
		out = strings.Trim(out, "-")
	}
	if out == "" || !dns1123LabelRe.MatchString(out) {
		// Last resort: just the hash with a leading alpha prefix.
		out = "x-" + h
	}
	return out
}

func generateServiceAccountName(instance *evalhubv1.EvalHub) string {
	return instance.Name + "-service"
}

// generateAPIAccessRoleName returns the name for the per-instance API access Role.
func generateAPIAccessRoleName(instance *evalhubv1.EvalHub) string {
	return instance.Name + "-service-access-role"
}

// generateJobsAPIAccessRoleName returns the name for the per-instance jobs API access Role.
// The name is namespace-qualified to avoid collisions when multiple EvalHub CRs with
// the same name in different namespaces create job resources in the same target namespace.
func generateJobsAPIAccessRoleName(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-job-access-role")
}

// generateServicePodLogsRoleName returns the name for the per-instance service pod-logs Role.
// The name is namespace-qualified to avoid collisions when multiple EvalHub CRs with
// the same name in different namespaces create job resources in the same target namespace.
func generateServicePodLogsRoleName(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-service-pod-logs-role")
}

func generateAuthReviewerClusterRoleBindingName(instance *evalhubv1.EvalHub) string {
	return instance.Name + "-" + instance.Namespace + "-auth-reviewer-crb"
}

// generateAuthReviewerClusterRoleBindingAppNameLabelValue returns a deterministic, DNS-1123 compatible
// label value (<=63 chars) derived from the full auth reviewer ClusterRoleBinding name.
func generateAuthReviewerClusterRoleBindingAppNameLabelValue(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(generateAuthReviewerClusterRoleBindingName(instance))
}

// createServiceAccount creates a service account for this instance's EvalHub API
func (r *EvalHubReconciler) createServiceAccount(ctx context.Context, instance *evalhubv1.EvalHub) error {
	serviceAccountName := generateServiceAccountName(instance)

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccountName,
			Namespace: instance.Namespace,
			Labels: map[string]string{
				"app":                        "eval-hub",
				"app.kubernetes.io/name":     normalizeDNS1123LabelValue(serviceAccountName),
				"app.kubernetes.io/instance": instance.Name,
				"app.kubernetes.io/part-of":  "eval-hub",
				"app.kubernetes.io/version":  constants.Version,
			},
		},
	}

	// Set instance as the owner and controller
	if err := ctrl.SetControllerReference(instance, sa, r.Scheme); err != nil {
		return err
	}

	// Check if this ServiceAccount already exists
	found := &corev1.ServiceAccount{}
	err := r.Get(ctx, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.FromContext(ctx).Info("Creating a new ServiceAccount", "Namespace", sa.Namespace, "Name", sa.Name)
		err = r.Create(ctx, sa)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	// Create ClusterRoleBinding for EvalHub SAR auth (tokenreviews/subjectaccessreviews only)
	err = r.createAuthReviewerClusterRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	// Create per-instance service access Role before RoleBinding.
	// The job access Role is created in createJobsServiceAccount.
	err = r.createAPIAccessRole(ctx, instance)
	if err != nil {
		return err
	}

	// Create namespace-scoped RoleBinding for EvalHub service access (evalhubs/proxy)
	err = r.createAPIAccessRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	// Create RoleBindings for split resource-manager roles (API SA only)
	err = r.createJobsWriterRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	err = r.createJobConfigRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	err = r.createHardwareProfilesReaderRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	err = r.createEventsRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	// Always grant the API SA hardwareprofiles get/list in the applications
	// namespace (r.Namespace: opendatahub on ODH, redhat-ods-applications on RHOAI),
	// regardless of where this EvalHub instance is deployed. EvalHub reads profiles
	// with its own SA token after kube-rbac-proxy (user token is not forwarded).
	err = r.createApplicationsHardwareProfilesReaderRoleBinding(ctx, instance, serviceAccountName)
	if err != nil {
		return err
	}

	err = r.createServicePodLogsRole(ctx, instance, instance.Namespace)
	if err != nil {
		return err
	}

	podLogsRBName := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-service-pod-logs-rb")
	err = r.createGenericRoleBinding(ctx, instance, podLogsRBName, serviceAccountName, rbacv1.RoleRef{
		Kind:     "Role",
		Name:     generateServicePodLogsRoleName(instance),
		APIGroup: rbacv1.GroupName,
	})
	if err != nil {
		return err
	}

	// Create MLFlow access RoleBinding for service SA only.
	// The job SA MLFlow binding is created alongside the job SA in createJobsServiceAccount.
	err = r.createMLFlowAccessRoleBinding(ctx, instance, serviceAccountName, "service", mlflowAccessClusterRoleName)
	if err != nil {
		return err
	}

	// Create RoleBindings for EvalHub API endpoints protected by SAR.
	// These bind the service SA to ClusterRoles that satisfy the kube-rbac-proxy
	// SAR checks for providers and collections endpoints.
	err = r.createGenericRoleBinding(ctx, instance, instance.Name+"-providers-access-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     providersAccessClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
	if err != nil {
		return err
	}

	err = r.createGenericRoleBinding(ctx, instance, instance.Name+"-collections-access-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     collectionsAccessClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
	if err != nil {
		return err
	}

	return nil
}

// authReviewerClusterRoleName is the ClusterRole for EvalHub SAR auth checks only.
// It contains only tokenreviews/create and subjectaccessreviews/create permissions.
const authReviewerClusterRoleName = "trustyai-service-operator-evalhub-auth-reviewer-role"

// Split resource-manager ClusterRole names.
// These replace the monolithic evalhub-resource-manager with function-specific roles.
const (
	jobsWriterClusterRoleName             = "trustyai-service-operator-evalhub-jobs-writer"
	jobConfigClusterRoleName              = "trustyai-service-operator-evalhub-job-config"
	hardwareProfilesReaderClusterRoleName = "trustyai-service-operator-evalhub-hardware-profiles-reader"
	// evalhubEventsClusterRoleName grants events create/patch in tenant namespaces so the
	// EvalHub server SA can emit Kubernetes Events on evaluation lifecycle transitions.
	// Bound per-tenant-namespace via a RoleBinding created by reconcileTenantNamespaces.
	evalhubEventsClusterRoleName = "trustyai-service-operator-evalhub-events"
)

// EvalHub API access ClusterRoles for SAR-protected endpoints.
// The kube-rbac-proxy auth config checks these virtual resources via SubjectAccessReview.
const (
	providersAccessClusterRoleName   = "trustyai-service-operator-evalhub-providers-access"
	collectionsAccessClusterRoleName = "trustyai-service-operator-evalhub-collections-access"
)

// modelSecretClusterRoleName is the ClusterRole that grants the eval-hub service SA
// get/create/delete on Secrets in tenant namespaces, enabling internalModelRef secret (ref-token) lifecycle.
const modelSecretClusterRoleName = "trustyai-service-operator-evalhub-model-secret"

// MLFlow access uses custom ClusterRoles scoped to the "mlflow.kubeflow.org" API group.
// MLFlow's kubernetes-workspace-provider checks permissions via SelfSubjectAccessReview
// against this group (not core Kubernetes resources). The ClusterRoles are pre-created
// at operator installation time (config/rbac/evalhub_mlflow_access_role.yaml and
// config/rbac/evalhub_mlflow_jobs_role.yaml).
const mlflowAccessClusterRoleName = "trustyai-service-operator-evalhub-mlflow-access"

// mlflowJobsAccessClusterRoleName is a restricted MLflow ClusterRole for job pods.
// Jobs only need create, get, list -- not update or delete.
const mlflowJobsAccessClusterRoleName = "trustyai-service-operator-evalhub-mlflow-jobs-access"

// createAPIAccessRole creates a per-instance namespaced Role with resourceNames
// scoped to this specific EvalHub instance. This ensures the SA can only access
// its own instance's evalhubs/proxy subresource.
func (r *EvalHubReconciler) createAPIAccessRole(ctx context.Context, instance *evalhubv1.EvalHub) error {
	log := log.FromContext(ctx)

	roleName := generateAPIAccessRoleName(instance)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: instance.Namespace,
			Labels: map[string]string{
				"app":                        "eval-hub",
				"app.kubernetes.io/name":     roleName,
				"app.kubernetes.io/instance": instance.Name,
				"app.kubernetes.io/part-of":  "eval-hub",
				"app.kubernetes.io/version":  constants.Version,
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups:     []string{"trustyai.opendatahub.io"},
				Resources:     []string{"evalhubs"},
				ResourceNames: []string{instance.Name},
				Verbs:         []string{"get"},
			},
			{
				APIGroups:     []string{"trustyai.opendatahub.io"},
				Resources:     []string{"evalhubs/proxy"},
				ResourceNames: []string{instance.Name},
				Verbs:         []string{"get", "create"},
			},
		},
	}

	if err := ctrl.SetControllerReference(instance, role, r.Scheme); err != nil {
		return err
	}

	found := &rbacv1.Role{}
	err := r.Get(ctx, types.NamespacedName{Name: role.Name, Namespace: role.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating API access Role", "Namespace", role.Namespace, "Name", role.Name)
		return r.Create(ctx, role)
	} else if err != nil {
		return err
	}

	// Role exists, check if rules need updating
	if !equalPolicyRules(found.Rules, role.Rules) {
		found.Rules = role.Rules
		log.Info("Updating API access Role rules", "Name", role.Name)
		return r.Update(ctx, found)
	}

	return nil
}

// createJobsAPIAccessRole creates a per-instance namespaced Role for the job SA.
// It authorizes lifecycle callbacks and read-only catalog requests through the
// EvalHub proxy in the namespace where the job runs.
func (r *EvalHubReconciler) createJobsAPIAccessRole(ctx context.Context, instance *evalhubv1.EvalHub, targetNamespace string) error {
	log := log.FromContext(ctx)

	roleName := generateJobsAPIAccessRoleName(instance)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: targetNamespace,
			Labels:    jobResourceLabels(instance, roleName),
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"trustyai.opendatahub.io"},
				Resources: []string{"status-events"},
				Verbs:     []string{"create"},
			},
			{
				APIGroups: []string{"trustyai.opendatahub.io"},
				Resources: []string{"providers", "collections"},
				Verbs:     []string{"get", "list"},
			},
		},
	}

	found := &rbacv1.Role{}
	err := r.Get(ctx, types.NamespacedName{Name: role.Name, Namespace: role.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating job access Role", "Namespace", role.Namespace, "Name", role.Name)
		return r.Create(ctx, role)
	} else if err != nil {
		return err
	}

	if !equalPolicyRules(found.Rules, role.Rules) {
		found.Rules = role.Rules
		log.Info("Updating job access Role rules", "Name", role.Name)
		return r.Update(ctx, found)
	}

	return nil
}

// createServicePodLogsRole creates a per-instance namespaced Role granting the EvalHub
// service SA read access to job pods and their logs in the target namespace.
func (r *EvalHubReconciler) createServicePodLogsRole(ctx context.Context, instance *evalhubv1.EvalHub, targetNamespace string) error {
	log := log.FromContext(ctx)

	roleName := generateServicePodLogsRoleName(instance)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: targetNamespace,
			Labels:    jobResourceLabels(instance, roleName),
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get", "list"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods/log"},
				Verbs:     []string{"get"},
			},
		},
	}

	found := &rbacv1.Role{}
	err := r.Get(ctx, types.NamespacedName{Name: role.Name, Namespace: role.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating service pod-logs Role", "Namespace", role.Namespace, "Name", role.Name)
		return r.Create(ctx, role)
	} else if err != nil {
		return err
	}

	if !equalPolicyRules(found.Rules, role.Rules) {
		found.Rules = role.Rules
		log.Info("Updating service pod-logs Role rules", "Name", role.Name)
		return r.Update(ctx, found)
	}

	return nil
}

// createMLFlowAccessRoleBinding creates a RoleBinding for a ServiceAccount to
// the specified MLflow ClusterRole in the instance namespace. This allows the
// ServiceAccount to pass MLFlow's kubernetes-auth SubjectAccessReview checks
// against the mlflow.kubeflow.org API group in the workspace namespace.
func (r *EvalHubReconciler) createMLFlowAccessRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string, suffix string, clusterRoleName string) error {
	log := log.FromContext(ctx)

	roleBindingName := instance.Name + "-mlflow-" + suffix + "-rb"
	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleBindingName,
			Namespace: instance.Namespace,
			Labels: map[string]string{
				"app":                        "eval-hub",
				"app.kubernetes.io/name":     roleBindingName,
				"app.kubernetes.io/instance": instance.Name,
				"app.kubernetes.io/part-of":  "eval-hub",
				"app.kubernetes.io/version":  constants.Version,
			},
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: instance.Namespace,
			},
		},
		RoleRef: rbacv1.RoleRef{
			Kind:     "ClusterRole",
			Name:     clusterRoleName,
			APIGroup: rbacv1.GroupName,
		},
	}

	// Set instance as the owner and controller
	if err := ctrl.SetControllerReference(instance, roleBinding, r.Scheme); err != nil {
		return err
	}

	// Check if this RoleBinding already exists
	found := &rbacv1.RoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: roleBinding.Name, Namespace: roleBinding.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating MLFlow access RoleBinding", "Namespace", roleBinding.Namespace, "Name", roleBinding.Name)
		return r.Create(ctx, roleBinding)
	} else if err != nil {
		return err
	}

	// RoleBinding exists, check if it needs updating
	subjectsEqual := equalRoleBindingSubjects(found.Subjects, roleBinding.Subjects)
	roleRefEqual := equalRoleBindingRoleRef(found.RoleRef, roleBinding.RoleRef)

	if !subjectsEqual || !roleRefEqual {
		if roleRefEqual && !subjectsEqual {
			found.Subjects = roleBinding.Subjects
			log.Info("Updating MLFlow access RoleBinding subjects", "Name", roleBinding.Name)
			return r.Update(ctx, found)
		} else if !roleRefEqual {
			log.Info("RoleRef differs, deleting and recreating MLFlow access RoleBinding", "Name", roleBinding.Name)
			if err := r.Delete(ctx, found); err != nil {
				return err
			}
			log.Info("Creating new MLFlow access RoleBinding", "Name", roleBinding.Name)
			return r.Create(ctx, roleBinding)
		}
	}

	return nil
}

// createAuthReviewerClusterRoleBinding creates a ClusterRoleBinding for EvalHub
// SAR auth checks (tokenreviews and subjectaccessreviews only). This is the only
// cluster-scoped binding needed for the EvalHub API ServiceAccount.
func (r *EvalHubReconciler) createAuthReviewerClusterRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	log := log.FromContext(ctx)

	clusterRoleBindingName := generateAuthReviewerClusterRoleBindingName(instance)
	clusterRoleBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: clusterRoleBindingName,
			Labels: map[string]string{
				"app":                        "eval-hub",
				"app.kubernetes.io/name":     generateAuthReviewerClusterRoleBindingAppNameLabelValue(instance),
				"app.kubernetes.io/instance": instance.Name,
				"app.kubernetes.io/part-of":  "eval-hub",
				"app.kubernetes.io/version":  constants.Version,
			},
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: instance.Namespace,
			},
		},
		RoleRef: rbacv1.RoleRef{
			Kind:     "ClusterRole",
			Name:     authReviewerClusterRoleName,
			APIGroup: rbacv1.GroupName,
		},
	}

	// Check if ClusterRoleBinding already exists
	found := &rbacv1.ClusterRoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: clusterRoleBindingName}, found)
	if err != nil && errors.IsNotFound(err) {
		// Note: We don't set owner references because ClusterRoleBindings cannot have namespace-scoped owners
		log.Info("Creating auth reviewer ClusterRoleBinding", "name", clusterRoleBindingName)
		return r.Create(ctx, clusterRoleBinding)
	} else if err != nil {
		return err
	}

	// ClusterRoleBinding already exists, check if it needs updating
	subjectsEqual := equalSubjects(found, clusterRoleBinding)
	roleRefEqual := equalRoleRef(found, clusterRoleBinding)

	if !subjectsEqual || !roleRefEqual {
		if roleRefEqual && !subjectsEqual {
			found.Subjects = clusterRoleBinding.Subjects
			log.Info("Updating auth reviewer ClusterRoleBinding subjects", "name", clusterRoleBindingName)
			return r.Update(ctx, found)
		} else if !roleRefEqual {
			log.Info("RoleRef differs, deleting and recreating auth reviewer ClusterRoleBinding", "name", clusterRoleBindingName)
			if err := r.Delete(ctx, found); err != nil {
				return err
			}
			log.Info("Creating new auth reviewer ClusterRoleBinding", "name", clusterRoleBindingName)
			return r.Create(ctx, clusterRoleBinding)
		}
	}

	return nil
}

// createAPIAccessRoleBinding creates a namespace-scoped RoleBinding for the service
// ServiceAccount to the per-instance Role for evalhubs/proxy access.
func (r *EvalHubReconciler) createAPIAccessRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	roleBindingName := instance.Name + "-service-access-rb"
	roleName := generateAPIAccessRoleName(instance)

	return r.createGenericRoleBinding(ctx, instance, roleBindingName, serviceAccountName, rbacv1.RoleRef{
		Kind:     "Role",
		Name:     roleName,
		APIGroup: rbacv1.GroupName,
	})
}

// createJobsAPIAccessRoleBinding creates a namespace-scoped RoleBinding for the job
// ServiceAccount to the per-instance Role for status events and catalog reads.
func (r *EvalHubReconciler) createJobsAPIAccessRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string, targetNamespace string) error {
	roleBindingName := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-job-access-rb")
	roleName := generateJobsAPIAccessRoleName(instance)

	return r.createJobRoleBinding(ctx, instance, roleBindingName, serviceAccountName, targetNamespace, rbacv1.RoleRef{
		Kind:     "Role",
		Name:     roleName,
		APIGroup: rbacv1.GroupName,
	})
}

// createJobsWriterRoleBinding creates a RoleBinding for the API SA to the
// jobs-writer ClusterRole (batch/jobs create,delete).
func (r *EvalHubReconciler) createJobsWriterRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	return r.createGenericRoleBinding(ctx, instance, instance.Name+"-job-writer-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     jobsWriterClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
}

// createJobConfigRoleBinding creates a RoleBinding for the API SA to the
// job-config ClusterRole (configmaps create,get,list).
func (r *EvalHubReconciler) createJobConfigRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	return r.createGenericRoleBinding(ctx, instance, instance.Name+"-job-config-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     jobConfigClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
}

// createHardwareProfilesReaderRoleBinding creates a RoleBinding for the API SA to
// the hardware-profiles-reader ClusterRole (hardwareprofiles get,list) in the
// instance namespace. Tenant namespaces receive a separate binding via reconcileTenantNamespaces.
// The applications namespace is covered by createApplicationsHardwareProfilesReaderRoleBinding.
func (r *EvalHubReconciler) createHardwareProfilesReaderRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	return r.createGenericRoleBinding(ctx, instance, instance.Name+"-hardware-profiles-reader-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     hardwareProfilesReaderClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
}

// createEventsRoleBinding creates a RoleBinding for the API SA to the evalhub-events
// ClusterRole (events create,patch) in the instance namespace. This covers single-tenant
// mode and any transitions where resolveNamespace falls back to the server's own namespace.
// Tenant namespaces receive a separate binding via reconcileTenantNamespaces.
func (r *EvalHubReconciler) createEventsRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	return r.createGenericRoleBinding(ctx, instance, instance.Name+"-events-rb", serviceAccountName, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     evalhubEventsClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
}

// generateApplicationsHardwareProfilesReaderRBName returns the RoleBinding name used to
// grant the API SA hardwareprofiles get/list in the applications namespace (r.Namespace).
func generateApplicationsHardwareProfilesReaderRBName(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-apps-ns-hp-reader-rb")
}

// isApplicationsHardwareProfilesReaderRoleBinding reports whether rb is the
// applications-namespace hardware-profiles-reader binding for this EvalHub instance.
func isApplicationsHardwareProfilesReaderRoleBinding(instance *evalhubv1.EvalHub, applicationsNamespace string, rb *rbacv1.RoleBinding) bool {
	return applicationsNamespace != "" &&
		rb.Namespace == applicationsNamespace &&
		rb.Name == generateApplicationsHardwareProfilesReaderRBName(instance)
}

// createApplicationsHardwareProfilesReaderRoleBinding creates a RoleBinding in the
// applications namespace (r.Namespace, from APPLICATIONS_NAMESPACE / operator SA ns) for
// the API SA so EvalHub can read HardwareProfile CRs there even when the instance
// (and its tenants) live elsewhere.
//
// Skipped when r.Namespace is empty or the instance already lives there — the
// instance-namespace binding from createHardwareProfilesReaderRoleBinding covers that case.
// Uses job resource labels (not owner refs) because the binding is cross-namespace;
// cleanup is handled by the finalizer and by exempting this binding from stale-tenant cleanup.
func (r *EvalHubReconciler) createApplicationsHardwareProfilesReaderRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, serviceAccountName string) error {
	if r.Namespace == "" || instance.Namespace == r.Namespace {
		return nil
	}

	return r.createJobRoleBinding(ctx, instance,
		generateApplicationsHardwareProfilesReaderRBName(instance),
		serviceAccountName,
		r.Namespace,
		rbacv1.RoleRef{
			Kind:     "ClusterRole",
			Name:     hardwareProfilesReaderClusterRoleName,
			APIGroup: rbacv1.GroupName,
		},
		instance.Namespace,
	)
}

// createJobRoleBinding creates a namespace-scoped RoleBinding for job resources.
// Unlike createGenericRoleBinding, it uses targetNamespace (not instance.Namespace),
// job labels (not owner references), and is suitable for cross-namespace use.
// The optional subjectNamespace parameter specifies which namespace the ServiceAccount
// lives in. If empty, it defaults to targetNamespace (same-namespace binding).
func (r *EvalHubReconciler) createJobRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, roleBindingName string, serviceAccountName string, targetNamespace string, roleRef rbacv1.RoleRef, subjectNamespace ...string) error {
	log := log.FromContext(ctx)

	saNS := targetNamespace
	if len(subjectNamespace) > 0 && subjectNamespace[0] != "" {
		saNS = subjectNamespace[0]
	}

	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleBindingName,
			Namespace: targetNamespace,
			Labels:    jobResourceLabels(instance, roleBindingName),
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: saNS,
			},
		},
		RoleRef: roleRef,
	}

	found := &rbacv1.RoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: roleBinding.Name, Namespace: roleBinding.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating job RoleBinding", "Namespace", roleBinding.Namespace, "Name", roleBinding.Name)
		return r.Create(ctx, roleBinding)
	} else if err != nil {
		return err
	}

	subjectsEqual := equalRoleBindingSubjects(found.Subjects, roleBinding.Subjects)
	roleRefEqual := equalRoleBindingRoleRef(found.RoleRef, roleBinding.RoleRef)

	if !subjectsEqual || !roleRefEqual {
		if roleRefEqual && !subjectsEqual {
			found.Subjects = roleBinding.Subjects
			log.Info("Updating job RoleBinding subjects", "Name", roleBinding.Name)
			return r.Update(ctx, found)
		} else if !roleRefEqual {
			log.Info("RoleRef differs, deleting and recreating job RoleBinding", "Name", roleBinding.Name)
			if err := r.Delete(ctx, found); err != nil {
				return err
			}
			log.Info("Creating new job RoleBinding", "Name", roleBinding.Name)
			return r.Create(ctx, roleBinding)
		}
	}

	return nil
}

// createTenantGroupRoleBinding creates a namespace-scoped RoleBinding in a tenant
// namespace that binds roleRef to the group every ServiceAccount in that namespace
// belongs to ("system:serviceaccounts:<namespace>").
//
// This is the reverse direction of createJobRoleBinding: it lets identities that
// already live in the tenant namespace (workbench pods, job pods, the eval-hub-sdk
// CLI run from inside them) call EvalHub's own REST API. EvalHub authorizes the
// providers and collections endpoints with a namespace-scoped SubjectAccessReview
// whose namespace comes from the X-Tenant header, so the grant has to live in the
// tenant namespace itself - a binding in the control-plane namespace cannot satisfy
// it.
//
// Like createJobRoleBinding it labels the object rather than setting an owner
// reference (the EvalHub CR lives in another namespace, and cross-namespace owner
// references are not permitted), so cleanupStaleTenantResources can remove it when
// the namespace loses the tenant label.
func (r *EvalHubReconciler) createTenantGroupRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, roleBindingName, targetNamespace string, roleRef rbacv1.RoleRef) error {
	log := log.FromContext(ctx)

	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleBindingName,
			Namespace: targetNamespace,
			Labels:    jobResourceLabels(instance, roleBindingName),
		},
		Subjects: []rbacv1.Subject{
			{
				APIGroup: rbacv1.GroupName,
				Kind:     "Group",
				Name:     "system:serviceaccounts:" + targetNamespace,
			},
		},
		RoleRef: roleRef,
	}

	found := &rbacv1.RoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: roleBinding.Name, Namespace: roleBinding.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating tenant group RoleBinding", "Namespace", roleBinding.Namespace, "Name", roleBinding.Name)
		return r.Create(ctx, roleBinding)
	} else if err != nil {
		return err
	}

	subjectsEqual := equalRoleBindingSubjects(found.Subjects, roleBinding.Subjects)
	roleRefEqual := equalRoleBindingRoleRef(found.RoleRef, roleBinding.RoleRef)
	if subjectsEqual && roleRefEqual {
		return nil
	}
	if !roleRefEqual {
		log.Info("RoleRef differs, deleting and recreating tenant group RoleBinding", "Name", roleBinding.Name)
		if err := r.Delete(ctx, found); err != nil {
			return err
		}
		return r.Create(ctx, roleBinding)
	}
	found.Subjects = roleBinding.Subjects
	log.Info("Updating tenant group RoleBinding subjects", "Name", roleBinding.Name)
	return r.Update(ctx, found)
}

// createGenericRoleBinding creates a namespace-scoped RoleBinding with the given
// name, subject SA, and role reference. Handles create-or-update logic including
// immutable RoleRef recreation.
func (r *EvalHubReconciler) createGenericRoleBinding(ctx context.Context, instance *evalhubv1.EvalHub, roleBindingName string, serviceAccountName string, roleRef rbacv1.RoleRef) error {
	log := log.FromContext(ctx)

	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleBindingName,
			Namespace: instance.Namespace,
			Labels: map[string]string{
				"app":                        "eval-hub",
				"app.kubernetes.io/name":     roleBindingName,
				"app.kubernetes.io/instance": instance.Name,
				"app.kubernetes.io/part-of":  "eval-hub",
				"app.kubernetes.io/version":  constants.Version,
			},
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: instance.Namespace,
			},
		},
		RoleRef: roleRef,
	}

	if err := ctrl.SetControllerReference(instance, roleBinding, r.Scheme); err != nil {
		return err
	}

	found := &rbacv1.RoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: roleBinding.Name, Namespace: roleBinding.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating RoleBinding", "Namespace", roleBinding.Namespace, "Name", roleBinding.Name)
		return r.Create(ctx, roleBinding)
	} else if err != nil {
		return err
	}

	subjectsEqual := equalRoleBindingSubjects(found.Subjects, roleBinding.Subjects)
	roleRefEqual := equalRoleBindingRoleRef(found.RoleRef, roleBinding.RoleRef)

	if !subjectsEqual || !roleRefEqual {
		if roleRefEqual && !subjectsEqual {
			found.Subjects = roleBinding.Subjects
			log.Info("Updating RoleBinding subjects", "Name", roleBinding.Name)
			return r.Update(ctx, found)
		} else if !roleRefEqual {
			log.Info("RoleRef differs, deleting and recreating RoleBinding", "Name", roleBinding.Name)
			if err := r.Delete(ctx, found); err != nil {
				return err
			}
			log.Info("Creating new RoleBinding", "Name", roleBinding.Name)
			return r.Create(ctx, roleBinding)
		}
	}

	return nil
}

// equalPolicyRules compares two slices of PolicyRules for equality.
func equalPolicyRules(a, b []rbacv1.PolicyRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equalStringSlices(a[i].APIGroups, b[i].APIGroups) ||
			!equalStringSlices(a[i].Resources, b[i].Resources) ||
			!equalStringSlices(a[i].ResourceNames, b[i].ResourceNames) ||
			!equalStringSlices(a[i].Verbs, b[i].Verbs) {
			return false
		}
	}
	return true
}

// equalStringSlices compares two string slices for equality (order-sensitive).
func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalRoleBindingSubjects compares subjects between two RoleBindings in an order-insensitive way.
func equalRoleBindingSubjects(existing, desired []rbacv1.Subject) bool {
	if len(existing) != len(desired) {
		return false
	}

	// Make copies so we don't mutate the original slices
	existingCopy := append([]rbacv1.Subject(nil), existing...)
	desiredCopy := append([]rbacv1.Subject(nil), desired...)

	less := func(a, b rbacv1.Subject) bool {
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	}

	sort.Slice(existingCopy, func(i, j int) bool {
		return less(existingCopy[i], existingCopy[j])
	})
	sort.Slice(desiredCopy, func(i, j int) bool {
		return less(desiredCopy[i], desiredCopy[j])
	})

	for i := range existingCopy {
		if existingCopy[i].Kind != desiredCopy[i].Kind ||
			existingCopy[i].Name != desiredCopy[i].Name ||
			existingCopy[i].Namespace != desiredCopy[i].Namespace {
			return false
		}
	}

	return true
}

// equalRoleBindingRoleRef compares role reference between two RoleBindings
func equalRoleBindingRoleRef(existing, desired rbacv1.RoleRef) bool {
	return existing.Kind == desired.Kind &&
		existing.Name == desired.Name &&
		existing.APIGroup == desired.APIGroup
}

// equalSubjects compares subjects between two ClusterRoleBindings in an order-insensitive way.
func equalSubjects(existing, desired *rbacv1.ClusterRoleBinding) bool {
	if len(existing.Subjects) != len(desired.Subjects) {
		return false
	}

	// Make copies so we don't mutate the original slices
	existingCopy := append([]rbacv1.Subject(nil), existing.Subjects...)
	desiredCopy := append([]rbacv1.Subject(nil), desired.Subjects...)

	less := func(a, b rbacv1.Subject) bool {
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	}

	sort.Slice(existingCopy, func(i, j int) bool {
		return less(existingCopy[i], existingCopy[j])
	})
	sort.Slice(desiredCopy, func(i, j int) bool {
		return less(desiredCopy[i], desiredCopy[j])
	})

	for i := range existingCopy {
		if existingCopy[i].Kind != desiredCopy[i].Kind ||
			existingCopy[i].Name != desiredCopy[i].Name ||
			existingCopy[i].Namespace != desiredCopy[i].Namespace {
			return false
		}
	}

	return true
}

// equalRoleRef compares role reference between two ClusterRoleBindings
func equalRoleRef(existing, desired *rbacv1.ClusterRoleBinding) bool {
	return existing.RoleRef.Kind == desired.RoleRef.Kind &&
		existing.RoleRef.Name == desired.RoleRef.Name &&
		existing.RoleRef.APIGroup == desired.RoleRef.APIGroup
}

// generateJobsServiceAccountName generates the name for the job service account.
// The name is namespace-qualified to avoid collisions when multiple EvalHub CRs with
// the same name in different namespaces create job resources in the same target namespace.
func generateJobsServiceAccountName(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-job")
}

// jobResourceInstanceID returns a deterministic, DNS-1123 compatible identifier
// that uniquely identifies an EvalHub instance across namespaces. This is used in
// both labels and resource names to prevent collisions when two same-named EvalHub
// CRs in different namespaces create job resources in the same target namespace.
func jobResourceInstanceID(instance *evalhubv1.EvalHub) string {
	return normalizeDNS1123LabelValue(instance.Name + "." + instance.Namespace)
}

// jobResourceLabels returns the standard labels for job-related resources. These labels
// are used for both identification and cleanup. Since job resources may live in a different
// namespace from the EvalHub CR, owner references cannot be used. Instead, the finalizer
// uses these labels to discover and delete job resources on CR deletion.
//
// The eval-hub.trustyai.opendatahub.io label encodes both name and namespace so that
// cleanup only affects resources belonging to the specific EvalHub instance.
func jobResourceLabels(instance *evalhubv1.EvalHub, resourceName string) map[string]string {
	return map[string]string{
		"app":                              "eval-hub",
		"app.kubernetes.io/name":           normalizeDNS1123LabelValue(resourceName),
		"app.kubernetes.io/instance":       instance.Name,
		"app.kubernetes.io/part-of":        "eval-hub",
		"app.kubernetes.io/component":      "job",
		"app.kubernetes.io/version":        constants.Version,
		"app.kubernetes.io/managed-by":     "trustyai-service-operator",
		"eval-hub.trustyai.opendatahub.io": jobResourceInstanceID(instance),
	}
}

func (r *EvalHubReconciler) reconcileJobDSPBinding(ctx context.Context, instance *evalhubv1.EvalHub, namespace string) error {
	name := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-pipelines-access-rb")
	return r.createJobRoleBinding(ctx, instance, name, generateJobsServiceAccountName(instance), namespace, rbacv1.RoleRef{
		Kind: "ClusterRole", Name: "trustyai-service-operator-evalhub-pipelines-access", APIGroup: rbacv1.GroupName,
	})
}

// createJobsServiceAccount creates a service account for jobs in the specified namespace,
// along with its associated RoleBindings (job access and MLFlow).
//
// The targetNamespace parameter specifies where the SA and bindings are created. This is
// the tenant namespace where job pods run. When the EvalHub service and jobs share a
// namespace (e.g. single-tenant), targetNamespace equals instance.Namespace.
//
// Job resources do not use owner references because Kubernetes does not support
// cross-namespace owner references. Cleanup is handled by the EvalHub finalizer,
// which discovers job resources by label.
func (r *EvalHubReconciler) createJobsServiceAccount(ctx context.Context, instance *evalhubv1.EvalHub, targetNamespace string) error {
	log := log.FromContext(ctx)
	serviceAccountName := generateJobsServiceAccountName(instance)

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccountName,
			Namespace: targetNamespace,
			Labels:    jobResourceLabels(instance, serviceAccountName),
		},
	}

	// Check if this ServiceAccount already exists
	found := &corev1.ServiceAccount{}
	err := r.Get(ctx, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace}, found)
	if err != nil && errors.IsNotFound(err) {
		log.Info("Creating job ServiceAccount", "Namespace", sa.Namespace, "Name", sa.Name)
		err = r.Create(ctx, sa)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	// Create job access Role and RoleBinding in the target namespace
	err = r.createJobsAPIAccessRole(ctx, instance, targetNamespace)
	if err != nil {
		return err
	}

	err = r.createJobsAPIAccessRoleBinding(ctx, instance, serviceAccountName, targetNamespace)
	if err != nil {
		return err
	}

	// Create MLFlow access RoleBinding for the job SA in the target namespace
	mlflowJobRBName := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-mlflow-job-rb")
	err = r.createJobRoleBinding(ctx, instance, mlflowJobRBName, serviceAccountName, targetNamespace, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     mlflowJobsAccessClusterRoleName,
		APIGroup: rbacv1.GroupName,
	})
	if err != nil {
		return err
	}

	// Create MLFlow access RoleBinding for the service SA in the target (tenant) namespace.
	// EvalHub creates experiments scoped to the tenant workspace, so its SA needs
	// mlflow.kubeflow.org/experiments permission there, not just in instance.Namespace.
	svcSAName := generateServiceAccountName(instance)
	mlflowSvcRBName := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-mlflow-service-rb")
	err = r.createJobRoleBinding(ctx, instance, mlflowSvcRBName, svcSAName, targetNamespace, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     mlflowAccessClusterRoleName,
		APIGroup: rbacv1.GroupName,
	}, instance.Namespace)
	if err != nil {
		return err
	}

	// Create model-secret RoleBinding for the service SA in the target (tenant) namespace.
	// The eval-hub service SA reads the real credential secret (model credential secret) and creates/deletes
	// the ephemeral ref-token secret (internalModelRef secret) in the tenant namespace during job submission.
	modelSecretRBName := normalizeDNS1123LabelValue(instance.Name + "-" + instance.Namespace + "-model-secret-rb")
	err = r.createJobRoleBinding(ctx, instance, modelSecretRBName, svcSAName, targetNamespace, rbacv1.RoleRef{
		Kind:     "ClusterRole",
		Name:     modelSecretClusterRoleName,
		APIGroup: rbacv1.GroupName,
	}, instance.Namespace)
	if err != nil {
		return err
	}

	return nil
}
