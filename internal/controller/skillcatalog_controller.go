/*
Copyright 2026 Kraftr.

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

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	// ManagedByLabel identifies Kubernetes workloads managed by carton-operator.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// ManagedByValue is the ManagedByLabel value applied to owned resources.
	ManagedByValue = "carton-operator"

	appNameLabel     = "app.kubernetes.io/name"
	appNameValue     = "carton-server"
	appInstanceLabel = "app.kubernetes.io/instance"

	serverContainerName = "carton-server"
	mcpPort             = 8080
	adminPort           = 9090
	nonRootUID          = int64(65532)
	nonRootGID          = int64(65532)

	// ConditionReady is the standard readiness condition type.
	ConditionReady = "Ready"
	// ConditionDegraded indicates a SkillCatalog has rollout or binding issues.
	ConditionDegraded = "Degraded"
	// ConditionProgressing indicates whether the catalog Deployment rollout is
	// still in flight, complete, or stalled.
	ConditionProgressing = "Progressing"

	reasonAvailable          = "Available"
	reasonScaledToZero       = "ScaledToZero"
	reasonProgressing        = "Progressing"
	reasonNominal            = "Nominal"
	reasonInvalidSkill       = "InvalidSkill"
	reasonNameCollision      = "NameCollision"
	reasonAwaitingValidation = "AwaitingValidation"

	// legacySkillsChecksumAnnotation was set on pod templates by the removed
	// validate-skills init container; it is stripped on reconcile.
	legacySkillsChecksumAnnotation = "mcp.kraftr.tech/skills-checksum"
	// servedSkillsAnnotation records, on the owned Deployment, the skills
	// projected onto its pod template (JSON list of ResolvedSkill). It is the
	// source of truth for what the catalog serves, used to retain a served
	// version when its binding's requested version cannot be mounted.
	servedSkillsAnnotation = "mcp.kraftr.tech/served-skills"
	reasonRetainedSkills   = "RetainedSkills"
	// reasonSkillIdentityChanged is the Warning Event emitted when a
	// skill:// name switches to another Skill.
	reasonSkillIdentityChanged = "SkillIdentityChanged"
	reasonRolloutStalled       = "RolloutStalled"
	reasonRolloutInProgress    = "RolloutInProgress"
	reasonRolloutComplete      = "Complete"
	reasonVersionConflict      = "VersionConflict"
	reasonMaxSkillsExceeded    = "MaxSkillsExceeded"
	reasonUnresolvedBindings   = "UnresolvedBindings"
	reasonMissingPullCreds     = "MissingPullCredentials"
)

// SkillCatalogReconciler reconciles a SkillCatalog object into a dedicated
// carton-server Deployment and ClusterIP Service.
type SkillCatalogReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	Recorder       events.EventRecorder
	ServerImage    string
	ServerLogLevel string
}

// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skills;skillbindings;skillcatalogs,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skillcatalogs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile projects all namespace SkillBindings targeting the requested
// SkillCatalog onto its owned Deployment and ClusterIP Service, then updates
// SkillCatalog.status.
func (r *SkillCatalogReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var catalog v1alpha1.SkillCatalog
	if err := r.Get(ctx, req.NamespacedName, &catalog); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	var bindingList v1alpha1.SkillBindingList
	if err := r.List(ctx, &bindingList, client.InNamespace(catalog.Namespace)); err != nil {
		return ctrl.Result{}, err
	}

	var skillList v1alpha1.SkillList
	if err := r.List(ctx, &skillList, client.InNamespace(catalog.Namespace)); err != nil {
		return ctrl.Result{}, err
	}

	skillsByName := make(map[string]*v1alpha1.Skill, len(skillList.Items))
	for i := range skillList.Items {
		s := &skillList.Items[i]
		skillsByName[s.Name] = s
	}

	secretsByName, err := listSkillPullSecrets(ctx, r.Client, catalog.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	served, err := r.servedSkills(ctx, &catalog)
	if err != nil {
		return ctrl.Result{}, err
	}
	res := ResolveForCatalogServing(&catalog, bindingList.Items, skillsByName, secretsByName, served)

	deploy, err := r.reconcileDeployment(ctx, &catalog, res.Accepted)
	if err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		for _, c := range identityChanges(served, res.Accepted) {
			r.Recorder.Eventf(&catalog, nil, corev1.EventTypeWarning, reasonSkillIdentityChanged, "Reconcile",
				"skill://%s now served by Skill %s@%s (%s) via SkillBinding %s, previously by Skill %s@%s (%s)",
				c.name, c.to.SkillName, c.to.Version, c.to.ImageReference, c.to.SourceBinding,
				c.from.SkillName, c.from.Version, c.from.ImageReference)
		}
	}

	if err := r.reconcileService(ctx, &catalog); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileStatus(ctx, &catalog, deploy, res); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// servedSkills reads the skills projected onto the catalog's Deployment. A
// missing Deployment or annotation (first reconcile, or an operator version
// that did not write it) yields none; an unreadable one is logged and ignored.
func (r *SkillCatalogReconciler) servedSkills(ctx context.Context, catalog *v1alpha1.SkillCatalog) ([]ResolvedSkill, error) {
	var deploy appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: catalog.Namespace, Name: catalog.Name}, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !metav1.IsControlledBy(&deploy, catalog) {
		return nil, nil
	}
	raw := deploy.Annotations[servedSkillsAnnotation]
	if raw == "" {
		return nil, nil
	}
	var served []ResolvedSkill
	if err := json.Unmarshal([]byte(raw), &served); err != nil {
		log.FromContext(ctx).Error(err, "ignoring unreadable served-skills annotation", "deployment", deploy.Name)
		return nil, nil
	}
	return served, nil
}

type identityChange struct {
	name     string
	from, to ResolvedSkill
}

// identityChanges lists the frontmatter.names whose serving Skill differs
// between the previously served set and the new one, sorted by name. A
// version change of the same Skill is an upgrade, not an identity change.
func identityChanges(served, accepted []ResolvedSkill) []identityChange {
	before := make(map[string]ResolvedSkill, len(served))
	for _, s := range served {
		if s.FrontmatterName != "" {
			before[s.FrontmatterName] = s
		}
	}
	var out []identityChange
	for _, s := range accepted {
		if prev, ok := before[s.FrontmatterName]; ok && prev.SkillName != s.SkillName {
			out = append(out, identityChange{name: s.FrontmatterName, from: prev, to: s})
		}
	}
	slices.SortFunc(out, func(a, b identityChange) int { return cmp.Compare(a.name, b.name) })
	return out
}

func (r *SkillCatalogReconciler) reconcileDeployment(
	ctx context.Context,
	catalog *v1alpha1.SkillCatalog,
	accepted []ResolvedSkill,
) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      catalog.Name,
			Namespace: catalog.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		if deploy.Labels == nil {
			deploy.Labels = make(map[string]string, 3)
		}
		deploy.Labels[appNameLabel] = appNameValue
		deploy.Labels[appInstanceLabel] = catalog.Name
		deploy.Labels[ManagedByLabel] = ManagedByValue

		servedJSON, err := json.Marshal(accepted)
		if err != nil {
			return err
		}
		if deploy.Annotations == nil {
			deploy.Annotations = make(map[string]string, 1)
		}
		deploy.Annotations[servedSkillsAnnotation] = string(servedJSON)

		replicas := int32(1)
		if catalog.Spec.Replicas != nil {
			replicas = *catalog.Spec.Replicas
		}
		deploy.Spec.Replicas = ptr.To(replicas)

		selectorLabels := map[string]string{
			appNameLabel:     appNameValue,
			appInstanceLabel: catalog.Name,
		}
		if deploy.Spec.Selector == nil {
			deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: selectorLabels}
		}

		deploy.Spec.Strategy = appsv1.DeploymentStrategy{
			Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxUnavailable: ptr.To(intstr.FromInt32(0)),
				MaxSurge:       ptr.To(intstr.FromInt32(1)),
			},
		}
		deploy.Spec.ProgressDeadlineSeconds = ptr.To(int32(120))

		if deploy.Spec.Template.Labels == nil {
			deploy.Spec.Template.Labels = make(map[string]string, 3)
		}
		deploy.Spec.Template.Labels[appNameLabel] = appNameValue
		deploy.Spec.Template.Labels[appInstanceLabel] = catalog.Name
		deploy.Spec.Template.Labels[ManagedByLabel] = ManagedByValue
		// Drop the skills-checksum annotation and validate-skills init
		// container written by earlier operator versions.
		delete(deploy.Spec.Template.Annotations, legacySkillsChecksumAnnotation)

		podSpec := &deploy.Spec.Template.Spec
		podSpec.AutomountServiceAccountToken = ptr.To(false)
		podSpec.TerminationGracePeriodSeconds = ptr.To(int64(30))
		podSpec.SecurityContext = &corev1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true),
			RunAsUser:    ptr.To(nonRootUID),
			RunAsGroup:   ptr.To(nonRootGID),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
		}

		podSpec.ImagePullSecrets = PodPullSecrets(catalog, accepted)

		var volumes []corev1.Volume
		var mounts []corev1.VolumeMount
		if len(accepted) > 0 {
			volumes = make([]corev1.Volume, 0, len(accepted))
			mounts = make([]corev1.VolumeMount, 0, len(accepted))
			for _, s := range accepted {
				volName := VolumeNameForSkill(s.SkillName)
				volumes = append(volumes, corev1.Volume{
					Name: volName,
					VolumeSource: corev1.VolumeSource{
						Image: &corev1.ImageVolumeSource{
							Reference:  s.ImageReference,
							PullPolicy: corev1.PullIfNotPresent,
						},
					},
				})
				mounts = append(mounts, corev1.VolumeMount{
					Name:      volName,
					MountPath: s.MountPath,
					ReadOnly:  true,
				})
			}
		}
		podSpec.Volumes = volumes

		if len(podSpec.Containers) != 1 || podSpec.Containers[0].Name != serverContainerName {
			podSpec.Containers = []corev1.Container{{Name: serverContainerName}}
		}
		c := &podSpec.Containers[0]
		c.Image = r.ServerImage
		c.Args = []string{
			"--skills-dir=/skills",
			fmt.Sprintf("--mcp-addr=:%d", mcpPort),
			fmt.Sprintf("--admin-addr=:%d", adminPort),
			"--log-level=" + r.serverLogLevel(),
		}
		c.Ports = []corev1.ContainerPort{
			{Name: "mcp", ContainerPort: mcpPort, Protocol: corev1.ProtocolTCP},
			{Name: "admin", ContainerPort: adminPort, Protocol: corev1.ProtocolTCP},
		}
		c.Resources = serverResources(catalog.Spec.Server)
		c.SecurityContext = &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		}
		c.Lifecycle = &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Sleep: &corev1.SleepAction{Seconds: 5},
			},
		}
		c.LivenessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   "/healthz",
					Port:   intstr.FromInt32(adminPort),
					Scheme: corev1.URISchemeHTTP,
				},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       10,
			TimeoutSeconds:      2,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   "/readyz",
					Port:   intstr.FromInt32(adminPort),
					Scheme: corev1.URISchemeHTTP,
				},
			},
			InitialDelaySeconds: 2,
			PeriodSeconds:       5,
			TimeoutSeconds:      2,
			SuccessThreshold:    1,
			FailureThreshold:    3,
		}
		c.StartupProbe = nil

		podSpec.InitContainers = nil
		c.VolumeMounts = mounts

		return controllerutil.SetControllerReference(catalog, deploy, r.Scheme)
	})
	if err != nil {
		return nil, err
	}

	return deploy, nil
}

func (r *SkillCatalogReconciler) reconcileService(
	ctx context.Context,
	catalog *v1alpha1.SkillCatalog,
) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      catalog.Name,
			Namespace: catalog.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if svc.Labels == nil {
			svc.Labels = make(map[string]string, 3)
		}
		svc.Labels[appNameLabel] = appNameValue
		svc.Labels[appInstanceLabel] = catalog.Name
		svc.Labels[ManagedByLabel] = ManagedByValue

		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Selector = map[string]string{
			appNameLabel:     appNameValue,
			appInstanceLabel: catalog.Name,
		}
		svc.Spec.Ports = []corev1.ServicePort{
			{
				Name:       "mcp",
				Protocol:   corev1.ProtocolTCP,
				Port:       mcpPort,
				TargetPort: intstr.FromInt32(mcpPort),
			},
		}

		return controllerutil.SetControllerReference(catalog, svc, r.Scheme)
	})
	return err
}

func (r *SkillCatalogReconciler) reconcileStatus(
	ctx context.Context,
	catalog *v1alpha1.SkillCatalog,
	deploy *appsv1.Deployment,
	res ResolutionResult,
) error {
	oldStatus := catalog.Status
	newStatus := catalog.Status.DeepCopy()

	newStatus.ObservedGeneration = catalog.Generation
	newStatus.Endpoint = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/mcp", catalog.Name, catalog.Namespace, mcpPort)
	newStatus.ReadyReplicas = deploy.Status.ReadyReplicas
	newStatus.BoundSkillCount = 0

	if len(res.Accepted) > 0 {
		bound := make([]v1alpha1.BoundSkillStatus, 0, len(res.Accepted))
		for _, s := range res.Accepted {
			bound = append(bound, v1alpha1.BoundSkillStatus{
				Name:           s.SkillName,
				Version:        s.Version,
				SourceBinding:  s.SourceBinding,
				ImageReference: s.ImageReference,
				MountPath:      s.MountPath,
				SkillName:      s.FrontmatterName,
				Retained:       s.Retained,
				RetainedReason: s.RetainedReason,
			})
			newStatus.BoundSkillCount++
		}
		newStatus.BoundSkills = bound
	} else {
		newStatus.BoundSkills = nil
	}

	desired := int32(1)
	if catalog.Spec.Replicas != nil {
		desired = *catalog.Spec.Replicas
	}

	readyCond := metav1.Condition{
		Type:               ConditionReady,
		ObservedGeneration: catalog.Generation,
	}
	switch {
	case desired == 0 && deploy.Status.ReadyReplicas == 0:
		readyCond.Status = metav1.ConditionTrue
		readyCond.Reason = reasonScaledToZero
		readyCond.Message = "Catalog is scaled to zero replicas"
	case desired > 0 &&
		deploy.Status.ObservedGeneration == deploy.Generation &&
		deploy.Status.UpdatedReplicas == desired &&
		deploy.Status.ReadyReplicas >= desired:
		readyCond.Status = metav1.ConditionTrue
		readyCond.Reason = reasonAvailable
		readyCond.Message = fmt.Sprintf("Deployment %s has %d/%d ready replicas", deploy.Name, deploy.Status.ReadyReplicas, desired)
	default:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = reasonProgressing
		readyCond.Message = fmt.Sprintf("Deployment %s is progressing (%d/%d ready replicas)", deploy.Name, deploy.Status.ReadyReplicas, desired)
	}
	apimeta.SetStatusCondition(&newStatus.Conditions, readyCond)
	apimeta.SetStatusCondition(&newStatus.Conditions, buildProgressingCondition(catalog.Generation, deploy, desired, res.AwaitingValidation))

	maxSkills := int32(DefaultMaxSkills)
	if catalog.Spec.MaxSkills != nil {
		maxSkills = *catalog.Spec.MaxSkills
	}

	degradedCond := buildDegradedCondition(catalog.Generation, deploy, res, maxSkills)
	apimeta.SetStatusCondition(&newStatus.Conditions, degradedCond)

	if apiequality.Semantic.DeepEqual(oldStatus, *newStatus) {
		return nil
	}

	oldDegraded := apimeta.FindStatusCondition(oldStatus.Conditions, ConditionDegraded)
	newDegraded := apimeta.FindStatusCondition(newStatus.Conditions, ConditionDegraded)

	catalog.Status = *newStatus
	if err := r.Status().Update(ctx, catalog); err != nil {
		return err
	}

	if r.Recorder != nil && newDegraded != nil && newDegraded.Status == metav1.ConditionTrue {
		if oldDegraded == nil ||
			oldDegraded.Status != metav1.ConditionTrue ||
			oldDegraded.Reason != newDegraded.Reason ||
			oldDegraded.Message != newDegraded.Message {
			r.Recorder.Eventf(catalog, nil, corev1.EventTypeWarning, newDegraded.Reason, "Reconcile", "%s", newDegraded.Message)
		}
	}

	return nil
}

func buildDegradedCondition(
	generation int64,
	deploy *appsv1.Deployment,
	res ResolutionResult,
	maxSkills int32,
) metav1.Condition {
	var reasons []string
	var parts []string

	if isRolloutStalled(deploy) {
		reasons = append(reasons, reasonRolloutStalled)
		parts = append(parts, fmt.Sprintf("Deployment %s rollout stalled (ProgressDeadlineExceeded)", deploy.Name))
	}
	if len(res.Invalid) > 0 {
		reasons = append(reasons, reasonInvalidSkill)
		invalid := make([]string, 0, len(res.Invalid))
		for _, v := range res.Invalid {
			invalid = append(invalid, fmt.Sprintf("%s@%s from %s (%s: %s)", v.SkillName, v.Version, v.BindingName, v.Reason, v.Message))
		}
		parts = append(parts, "invalid skills not mounted: "+strings.Join(invalid, ", "))
	}
	if len(res.NameCollisions) > 0 {
		reasons = append(reasons, reasonNameCollision)
		collisions := make([]string, 0, len(res.NameCollisions))
		for _, c := range res.NameCollisions {
			collisions = append(collisions, fmt.Sprintf("%s@%s from %s declares frontmatter.name %q already served by %s from %s",
				c.SkillName, c.Version, c.BindingName, c.FrontmatterName, c.WinningSkill, c.WinningBinding))
		}
		parts = append(parts, "name collision: "+strings.Join(collisions, ", "))
	}
	if len(res.Conflicts) > 0 {
		reasons = append(reasons, reasonVersionConflict)
		conflicts := make([]string, 0, len(res.Conflicts))
		for _, c := range res.Conflicts {
			conflicts = append(conflicts, fmt.Sprintf("%s@%s from %s conflicts with %s from %s",
				c.SkillName, c.RequestedVersion, c.BindingName, c.WinningVersion, c.WinningBinding))
		}
		parts = append(parts, "version conflict: "+strings.Join(conflicts, ", "))
	}
	if len(res.Overflowed) > 0 {
		reasons = append(reasons, reasonMaxSkillsExceeded)
		overflow := make([]string, 0, len(res.Overflowed))
		for _, o := range res.Overflowed {
			overflow = append(overflow, fmt.Sprintf("%s (%s)", o.SkillName, o.BindingName))
		}
		parts = append(parts, fmt.Sprintf("maxSkills limit (%d) exceeded by: %s", maxSkills, strings.Join(overflow, ", ")))
	}
	if len(res.MissingSkills) > 0 || len(res.MissingVersions) > 0 {
		reasons = append(reasons, reasonUnresolvedBindings)
		var missing []string
		if len(res.MissingSkills) > 0 {
			missing = append(missing, "missing skills: "+strings.Join(res.MissingSkills, ", "))
		}
		if len(res.MissingVersions) > 0 {
			missing = append(missing, "missing versions: "+strings.Join(res.MissingVersions, ", "))
		}
		parts = append(parts, "unresolved bindings ("+strings.Join(missing, "; ")+")")
	}
	if len(res.CredentialIssues) > 0 {
		reasons = append(reasons, reasonMissingPullCreds)
		issues := make([]string, 0, len(res.CredentialIssues))
		for _, c := range res.CredentialIssues {
			issues = append(issues, fmt.Sprintf("%s@%s from %s: %s", c.SkillName, c.Version, c.BindingName, c.Message))
		}
		parts = append(parts, "missing pull credentials: "+strings.Join(issues, ", "))
	}

	// Retention while the new version validates is reported by Progressing
	// (AwaitingValidation), not as degradation.
	var retained []string
	for _, s := range res.Accepted {
		if s.Retained && s.RetainedReason != StateAwaitingValidation {
			retained = append(retained, fmt.Sprintf("%s@%s from %s (%s)", s.SkillName, s.Version, s.SourceBinding, s.RetainedReason))
		}
	}
	if len(retained) > 0 {
		reasons = append(reasons, reasonRetainedSkills)
		parts = append(parts, "still serving previous versions: "+strings.Join(retained, ", "))
	}

	if len(reasons) == 0 {
		return metav1.Condition{
			Type:               ConditionDegraded,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: generation,
			Reason:             reasonNominal,
			Message:            "All bound skills resolved and deployment is healthy",
		}
	}

	return metav1.Condition{
		Type:               ConditionDegraded,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
		Reason:             reasons[0],
		Message:            strings.Join(parts, "; "),
	}
}

// buildProgressingCondition mirrors the Deployment rollout state so a catalog
// whose new pods are not yet ready is distinguishable from a settled one during
// the progressDeadlineSeconds window, before RolloutStalled is reported.
func buildProgressingCondition(generation int64, deploy *appsv1.Deployment, desired int32, awaiting []ValidationDetail) metav1.Condition {
	cond := metav1.Condition{
		Type:               ConditionProgressing,
		ObservedGeneration: generation,
	}
	st := deploy.Status
	switch {
	case isRolloutStalled(deploy):
		cond.Status = metav1.ConditionFalse
		cond.Reason = reasonRolloutStalled
		cond.Message = fmt.Sprintf("Deployment %s rollout stalled (ProgressDeadlineExceeded): %d/%d updated, %d old replicas still serving",
			deploy.Name, st.UpdatedReplicas, desired, max(st.Replicas-st.UpdatedReplicas, 0))
	case st.ObservedGeneration < deploy.Generation:
		cond.Status = metav1.ConditionTrue
		cond.Reason = reasonRolloutInProgress
		cond.Message = fmt.Sprintf("Deployment %s spec change not yet observed", deploy.Name)
	case st.UpdatedReplicas == desired && st.Replicas == desired && st.AvailableReplicas >= desired && len(awaiting) > 0:
		cond.Status = metav1.ConditionTrue
		cond.Reason = reasonAwaitingValidation
		pending := make([]string, 0, len(awaiting))
		for _, a := range awaiting {
			pending = append(pending, fmt.Sprintf("%s@%s from %s", a.SkillName, a.Version, a.BindingName))
		}
		cond.Message = "Waiting for validation of " + strings.Join(pending, ", ")
	case st.UpdatedReplicas == desired && st.Replicas == desired && st.AvailableReplicas >= desired:
		cond.Status = metav1.ConditionFalse
		cond.Reason = reasonRolloutComplete
		cond.Message = fmt.Sprintf("Deployment %s rollout complete (%d/%d updated replicas available)", deploy.Name, desired, desired)
	default:
		cond.Status = metav1.ConditionTrue
		cond.Reason = reasonRolloutInProgress
		cond.Message = fmt.Sprintf("Deployment %s rollout in progress (%d/%d updated, %d old replicas still serving)",
			deploy.Name, st.UpdatedReplicas, desired, max(st.Replicas-st.UpdatedReplicas, 0))
	}
	return cond
}

func isRolloutStalled(deploy *appsv1.Deployment) bool {
	for _, cond := range deploy.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing &&
			cond.Status == corev1.ConditionFalse &&
			cond.Reason == "ProgressDeadlineExceeded" {
			return true
		}
	}
	return false
}

func serverResources(serverCfg *v1alpha1.ServerConfig) corev1.ResourceRequirements {
	if serverCfg != nil && (len(serverCfg.Resources.Requests) > 0 || len(serverCfg.Resources.Limits) > 0) {
		return *serverCfg.Resources.DeepCopy()
	}
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
}

func (r *SkillCatalogReconciler) serverLogLevel() string {
	if r.ServerLogLevel == "" {
		return "info"
	}
	return r.ServerLogLevel
}

// SetupWithManager registers the SkillCatalogReconciler and its watches with mgr.
func (r *SkillCatalogReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.SkillCatalog{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(
			&v1alpha1.SkillBinding{},
			skillBindingCatalogHandler(),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&v1alpha1.Skill{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForSkill),
			builder.WithPredicates(skillSpecOrValidationChanged()),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForSecret),
		).
		Complete(r)
}

func skillBindingCatalogHandler() handler.EventHandler {
	enqueueRefs := func(ns string, refs []v1alpha1.CatalogReference, seen map[string]struct{}, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		for _, ref := range refs {
			if _, ok := seen[ref.Name]; ok {
				continue
			}
			seen[ref.Name] = struct{}{}
			q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ref.Name}})
		}
	}

	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			b, ok := e.Object.(*v1alpha1.SkillBinding)
			if !ok {
				return
			}
			enqueueRefs(b.Namespace, b.Spec.CatalogRefs, make(map[string]struct{}), q)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			seen := make(map[string]struct{})
			if oldB, ok := e.ObjectOld.(*v1alpha1.SkillBinding); ok {
				enqueueRefs(oldB.Namespace, oldB.Spec.CatalogRefs, seen, q)
			}
			if newB, ok := e.ObjectNew.(*v1alpha1.SkillBinding); ok {
				enqueueRefs(newB.Namespace, newB.Spec.CatalogRefs, seen, q)
			}
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			b, ok := e.Object.(*v1alpha1.SkillBinding)
			if !ok {
				return
			}
			enqueueRefs(b.Namespace, b.Spec.CatalogRefs, make(map[string]struct{}), q)
		},
		GenericFunc: func(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			b, ok := e.Object.(*v1alpha1.SkillBinding)
			if !ok {
				return
			}
			enqueueRefs(b.Namespace, b.Spec.CatalogRefs, make(map[string]struct{}), q)
		},
	}
}

func (r *SkillCatalogReconciler) requestsForSkill(ctx context.Context, obj client.Object) []reconcile.Request {
	var bindingList v1alpha1.SkillBindingList
	if err := r.List(ctx, &bindingList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing SkillBindings for Skill watch", "skill", obj.GetName())
		return nil
	}

	seen := make(map[string]struct{})
	var reqs []reconcile.Request
	for _, b := range bindingList.Items {
		if b.Spec.SkillRef.Name != obj.GetName() {
			continue
		}
		for _, ref := range b.Spec.CatalogRefs {
			if _, ok := seen[ref.Name]; ok {
				continue
			}
			seen[ref.Name] = struct{}{}
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: obj.GetNamespace(),
					Name:      ref.Name,
				},
			})
		}
	}
	return reqs
}

func (r *SkillCatalogReconciler) requestsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	var skillList v1alpha1.SkillList
	if err := r.List(ctx, &skillList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing Skills for Secret watch", "secret", obj.GetName())
		return nil
	}

	seen := make(map[string]struct{})
	var reqs []reconcile.Request
	for i := range skillList.Items {
		if !skillReferencesSecret(&skillList.Items[i], obj.GetName()) {
			continue
		}
		for _, req := range r.requestsForSkill(ctx, &skillList.Items[i]) {
			if _, ok := seen[req.Name]; ok {
				continue
			}
			seen[req.Name] = struct{}{}
			reqs = append(reqs, req)
		}
	}
	return reqs
}

// listSkillPullSecrets returns the opted-in pull Secrets of namespace keyed by name.
func listSkillPullSecrets(ctx context.Context, c client.Reader, namespace string) (map[string]*corev1.Secret, error) {
	var secretList corev1.SecretList
	if err := c.List(ctx, &secretList,
		client.InNamespace(namespace),
		client.MatchingLabels{SkillPullSecretLabel: SkillPullSecretLabelValue},
	); err != nil {
		return nil, err
	}
	secretsByName := make(map[string]*corev1.Secret, len(secretList.Items))
	for i := range secretList.Items {
		secretsByName[secretList.Items[i].Name] = &secretList.Items[i]
	}
	return secretsByName, nil
}
