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
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

// Target binding states reported in SkillBinding.status.catalogStatuses.
const (
	// StateBound indicates the requested Skill version is projected onto the target catalog.
	StateBound = "Bound"
	// StatePending indicates the target catalog has not yet reconciled this binding.
	StatePending = "Pending"
	// StateSkillNotFound indicates the referenced Skill CR does not exist in the namespace.
	StateSkillNotFound = "SkillNotFound"
	// StateVersionNotFound indicates the requested version does not exist on the Skill CR.
	StateVersionNotFound = "VersionNotFound"
	// StateCatalogNotFound indicates the target SkillCatalog CR does not exist in the namespace.
	StateCatalogNotFound = "CatalogNotFound"
	// StateVersionConflict indicates another binding owns the Skill at a different version.
	StateVersionConflict = "VersionConflict"
	// StateMaxSkillsExceeded indicates the target SkillCatalog has reached its maxSkills limit.
	StateMaxSkillsExceeded = "MaxSkillsExceeded"
	// StateMissingPullCredentials indicates the Skill's imagePullSecrets do not cover its registry.
	StateMissingPullCredentials = "MissingPullCredentials"
	// StateAwaitingValidation indicates the requested version's validation Job
	// has not reported yet.
	StateAwaitingValidation = "AwaitingValidation"
	// StateInvalidSkill indicates the requested version failed validation.
	StateInvalidSkill = "InvalidSkill"
	// StateNameCollision indicates another Skill bound to the catalog already
	// serves the same SKILL.md frontmatter.name.
	StateNameCollision = "NameCollision"
)

const (

	// Binding target reasons.
	reasonMounted                  = "Mounted"
	reasonAwaitingCatalogReconcile = "AwaitingCatalogReconcile"
	reasonMissingSkill             = "MissingSkill"
	reasonMissingVersion           = "MissingVersion"
	reasonMissingCatalog           = "MissingCatalog"
	reasonConflictingVersionBound  = "ConflictingVersionBound"
	reasonCatalogCapacityReached   = "CatalogCapacityReached"
	reasonPullSecretMismatch       = "PullSecretMismatch"
	reasonValidationPending        = "ValidationPending"
	reasonFrontmatterNameTaken     = "FrontmatterNameTaken"
	reasonPreviousVersionRetained  = "PreviousVersionRetained"

	// Aggregate SkillBinding Ready condition reasons.
	reasonAllBound       = "AllBound"
	reasonPartialBinding = "PartialBinding"
	reasonPending        = "Pending"
	reasonUnbound        = "Unbound"
)

// SkillBindingReconciler projects Skill and SkillCatalog state onto
// SkillBinding.status without re-running catalog binding resolution.
type SkillBindingReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skillbindings;skills;skillcatalogs,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skillbindings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile computes per-catalog binding statuses and aggregate readiness for
// the requested SkillBinding.
func (r *SkillBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var binding v1alpha1.SkillBinding
	if err := r.Get(ctx, req.NamespacedName, &binding); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	skillName := binding.Spec.SkillRef.Name
	version := binding.Spec.SkillRef.Version

	var skill v1alpha1.Skill
	skillFound := true
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: skillName}, &skill); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		skillFound = false
	}

	versionFound := false
	var imageRef string
	if skillFound {
		imageRef, versionFound = findSkillVersion(&skill, version)
	}

	var credErr error
	if versionFound && len(skill.Spec.ImagePullSecrets) > 0 {
		secretsByName, err := listSkillPullSecrets(ctx, r.Client, binding.Namespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		credErr = CheckSkillPullCredentials(&skill, imageRef, secretsByName)
	}

	var validation *v1alpha1.SkillVersionStatus
	if versionFound {
		validation = ValidationFor(&skill, version, imageRef)
	}

	sortedRefs := make([]v1alpha1.CatalogReference, len(binding.Spec.CatalogRefs))
	copy(sortedRefs, binding.Spec.CatalogRefs)
	slices.SortFunc(sortedRefs, func(a, b v1alpha1.CatalogReference) int {
		return cmp.Compare(a.Name, b.Name)
	})

	catalogStatuses := make([]v1alpha1.CatalogBindingStatus, 0, len(sortedRefs))
	boundCount := 0
	pendingCount := 0

	for _, ref := range sortedRefs {
		cs, err := r.evaluateTarget(ctx, &binding, ref.Name, skillFound, versionFound, credErr, validation)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.noteRetained(ctx, &binding, &cs); err != nil {
			return ctrl.Result{}, err
		}
		switch cs.State {
		case StateBound:
			boundCount++
		case StatePending:
			pendingCount++
		}
		catalogStatuses = append(catalogStatuses, cs)
	}

	oldStatus := binding.Status
	newStatus := binding.Status.DeepCopy()
	newStatus.ObservedGeneration = binding.Generation
	newStatus.CatalogStatuses = catalogStatuses
	newStatus.BoundTargets = fmt.Sprintf("%d/%d", boundCount, len(catalogStatuses))

	readyCond := metav1.Condition{
		Type:               ConditionReady,
		ObservedGeneration: binding.Generation,
	}
	total := len(catalogStatuses)
	switch {
	case total > 0 && boundCount == total:
		readyCond.Status = metav1.ConditionTrue
		readyCond.Reason = reasonAllBound
		readyCond.Message = fmt.Sprintf("Bound %s@%s to all %d target catalog(s)", skillName, version, total)
	case boundCount > 0:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = reasonPartialBinding
		readyCond.Message = fmt.Sprintf("Bound %s@%s to %d of %d target catalog(s)", skillName, version, boundCount, total)
	case pendingCount > 0:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = reasonPending
		readyCond.Message = fmt.Sprintf("Waiting for %d target catalog(s) to reconcile %s@%s", pendingCount, skillName, version)
	default:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = reasonUnbound
		readyCond.Message = fmt.Sprintf("0 of %d target catalog(s) bound for %s@%s", total, skillName, version)
	}
	apimeta.SetStatusCondition(&newStatus.Conditions, readyCond)

	if apiequality.Semantic.DeepEqual(oldStatus, *newStatus) {
		return ctrl.Result{}, nil
	}

	binding.Status = *newStatus
	if err := r.Status().Update(ctx, &binding); err != nil {
		return ctrl.Result{}, err
	}

	if r.Recorder != nil {
		r.emitTargetEvents(&binding, oldStatus.CatalogStatuses, newStatus.CatalogStatuses)
	}

	return ctrl.Result{}, nil
}

func (r *SkillBindingReconciler) evaluateTarget(
	ctx context.Context,
	binding *v1alpha1.SkillBinding,
	catalogName string,
	skillFound bool,
	versionFound bool,
	credErr error,
	validation *v1alpha1.SkillVersionStatus,
) (v1alpha1.CatalogBindingStatus, error) {
	skillName := binding.Spec.SkillRef.Name
	version := binding.Spec.SkillRef.Version

	if !skillFound {
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateSkillNotFound,
			Reason:  reasonMissingSkill,
			Message: fmt.Sprintf("Skill %s not found in namespace %s", skillName, binding.Namespace),
		}, nil
	}

	if !versionFound {
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateVersionNotFound,
			Reason:  reasonMissingVersion,
			Message: fmt.Sprintf("Version %s not found on Skill %s", version, skillName),
		}, nil
	}

	if credErr != nil {
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateMissingPullCredentials,
			Reason:  reasonPullSecretMismatch,
			Message: credErr.Error(),
		}, nil
	}

	switch {
	case validation == nil || validation.State == SkillVersionPending:
		msg := fmt.Sprintf("Waiting for validation of %s@%s", skillName, version)
		if validation != nil && validation.Message != "" {
			msg += ": " + validation.Message
		}
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateAwaitingValidation,
			Reason:  reasonValidationPending,
			Message: msg,
		}, nil
	case validation.State == SkillVersionInvalid:
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateInvalidSkill,
			Reason:  validation.Reason,
			Message: fmt.Sprintf("%s@%s failed validation: %s", skillName, version, validation.Message),
		}, nil
	}

	var catalog v1alpha1.SkillCatalog
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: catalogName}, &catalog); err != nil {
		if apierrors.IsNotFound(err) {
			return v1alpha1.CatalogBindingStatus{
				Name:    catalogName,
				State:   StateCatalogNotFound,
				Reason:  reasonMissingCatalog,
				Message: fmt.Sprintf("SkillCatalog %s not found in namespace %s", catalogName, binding.Namespace),
			}, nil
		}
		return v1alpha1.CatalogBindingStatus{}, err
	}

	if winner := frontmatterOwner(catalog.Status.BoundSkills, skillName, validation.SkillName); winner != nil {
		return v1alpha1.CatalogBindingStatus{
			Name:   catalogName,
			State:  StateNameCollision,
			Reason: reasonFrontmatterNameTaken,
			Message: fmt.Sprintf("%s@%s declares frontmatter.name %q, already served in catalog %s by Skill %s via SkillBinding %s",
				skillName, version, validation.SkillName, catalogName, winner.Name, winner.SourceBinding),
		}, nil
	}

	for _, entry := range catalog.Status.BoundSkills {
		if entry.Name != skillName {
			continue
		}
		if entry.Version == version {
			return v1alpha1.CatalogBindingStatus{
				Name:    catalogName,
				State:   StateBound,
				Reason:  reasonMounted,
				Message: fmt.Sprintf("Mounted %s@%s in Deployment %s at %s", skillName, version, catalogName, entry.MountPath),
			}, nil
		}
		if entry.SourceBinding == binding.Name && entry.Retained && entry.RetainedReason != "" {
			// The catalog keeps serving the previous version; noteRetained
			// names it in the message.
			return v1alpha1.CatalogBindingStatus{
				Name:    catalogName,
				State:   entry.RetainedReason,
				Reason:  reasonPreviousVersionRetained,
				Message: fmt.Sprintf("%s@%s cannot be mounted in catalog %s (%s)", skillName, version, catalogName, entry.RetainedReason),
			}, nil
		}
		if entry.SourceBinding != binding.Name {
			return v1alpha1.CatalogBindingStatus{
				Name:    catalogName,
				State:   StateVersionConflict,
				Reason:  reasonConflictingVersionBound,
				Message: fmt.Sprintf("Catalog %s already binds %s@%s via SkillBinding %s", catalogName, skillName, entry.Version, entry.SourceBinding),
			}, nil
		}
		// Same sourceBinding indicates an in-place version upgrade awaiting
		// SkillCatalogReconciler convergence.
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StatePending,
			Reason:  reasonAwaitingCatalogReconcile,
			Message: fmt.Sprintf("Waiting for SkillCatalog %s to reconcile %s@%s", catalogName, skillName, version),
		}, nil
	}

	maxSkills := int32(DefaultMaxSkills)
	if catalog.Spec.MaxSkills != nil {
		maxSkills = *catalog.Spec.MaxSkills
	}
	if catalog.Status.BoundSkillCount >= maxSkills {
		return v1alpha1.CatalogBindingStatus{
			Name:    catalogName,
			State:   StateMaxSkillsExceeded,
			Reason:  reasonCatalogCapacityReached,
			Message: fmt.Sprintf("Catalog %s has reached maxSkills limit (%d)", catalogName, maxSkills),
		}, nil
	}

	return v1alpha1.CatalogBindingStatus{
		Name:    catalogName,
		State:   StatePending,
		Reason:  reasonAwaitingCatalogReconcile,
		Message: fmt.Sprintf("Waiting for SkillCatalog %s to mount %s@%s", catalogName, skillName, version),
	}, nil
}

// noteRetained appends to a target that is not Bound the version the catalog
// still serves on behalf of this binding, if any.
func (r *SkillBindingReconciler) noteRetained(ctx context.Context, binding *v1alpha1.SkillBinding, cs *v1alpha1.CatalogBindingStatus) error {
	if cs.State == StateBound || cs.State == StateCatalogNotFound {
		return nil
	}
	var catalog v1alpha1.SkillCatalog
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: cs.Name}, &catalog); err != nil {
		return client.IgnoreNotFound(err)
	}
	for _, entry := range catalog.Status.BoundSkills {
		if entry.Retained && entry.Name == binding.Spec.SkillRef.Name && entry.SourceBinding == binding.Name {
			cs.Message += fmt.Sprintf("; catalog %s keeps serving %s@%s until then", cs.Name, entry.Name, entry.Version)
			return nil
		}
	}
	return nil
}

// frontmatterOwner returns the bound entry of another Skill serving
// frontmatterName, or nil.
func frontmatterOwner(bound []v1alpha1.BoundSkillStatus, skillName, frontmatterName string) *v1alpha1.BoundSkillStatus {
	for i := range bound {
		if bound[i].Name != skillName && bound[i].SkillName != "" && bound[i].SkillName == frontmatterName {
			return &bound[i]
		}
	}
	return nil
}

func (r *SkillBindingReconciler) emitTargetEvents(
	binding *v1alpha1.SkillBinding,
	oldStatuses []v1alpha1.CatalogBindingStatus,
	newStatuses []v1alpha1.CatalogBindingStatus,
) {
	oldByName := make(map[string]v1alpha1.CatalogBindingStatus, len(oldStatuses))
	for _, s := range oldStatuses {
		oldByName[s.Name] = s
	}

	for _, ns := range newStatuses {
		if ns.State == StatePending {
			continue
		}
		if os, exists := oldByName[ns.Name]; exists &&
			os.State == ns.State &&
			os.Reason == ns.Reason &&
			os.Message == ns.Message {
			continue
		}
		eventType := corev1.EventTypeWarning
		if ns.State == StateBound {
			eventType = corev1.EventTypeNormal
		}
		r.Recorder.Eventf(binding, nil, eventType, ns.Reason, "Bind", "%s", ns.Message)
	}
}

// SetupWithManager registers the SkillBindingReconciler and its watches with mgr.
func (r *SkillBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.SkillBinding{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&v1alpha1.Skill{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForSkill),
			builder.WithPredicates(skillSpecOrValidationChanged()),
		).
		Watches(
			&v1alpha1.SkillCatalog{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForCatalog),
			builder.WithPredicates(catalogBindingPredicate()),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForSecret),
		).
		Complete(r)
}

func catalogBindingPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCat, okOld := e.ObjectOld.(*v1alpha1.SkillCatalog)
			newCat, okNew := e.ObjectNew.(*v1alpha1.SkillCatalog)
			if !okOld || !okNew {
				return true
			}
			return !apiequality.Semantic.DeepEqual(oldCat.Spec.MaxSkills, newCat.Spec.MaxSkills) ||
				!apiequality.Semantic.DeepEqual(oldCat.Status.BoundSkills, newCat.Status.BoundSkills) ||
				oldCat.Status.BoundSkillCount != newCat.Status.BoundSkillCount
		},
	}
}

func (r *SkillBindingReconciler) requestsForSkill(ctx context.Context, obj client.Object) []reconcile.Request {
	var bindingList v1alpha1.SkillBindingList
	if err := r.List(ctx, &bindingList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing SkillBindings for Skill watch", "skill", obj.GetName())
		return nil
	}

	var reqs []reconcile.Request
	for _, b := range bindingList.Items {
		if b.Spec.SkillRef.Name != obj.GetName() {
			continue
		}
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: b.Namespace, Name: b.Name},
		})
	}
	return reqs
}

func (r *SkillBindingReconciler) requestsForCatalog(ctx context.Context, obj client.Object) []reconcile.Request {
	var bindingList v1alpha1.SkillBindingList
	if err := r.List(ctx, &bindingList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing SkillBindings for SkillCatalog watch", "catalog", obj.GetName())
		return nil
	}

	var reqs []reconcile.Request
	for _, b := range bindingList.Items {
		if !bindingTargetsCatalog(&b, obj.GetName()) {
			continue
		}
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: b.Namespace, Name: b.Name},
		})
	}
	return reqs
}

func (r *SkillBindingReconciler) requestsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	var skillList v1alpha1.SkillList
	if err := r.List(ctx, &skillList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing Skills for Secret watch", "secret", obj.GetName())
		return nil
	}

	var reqs []reconcile.Request
	for i := range skillList.Items {
		if skillReferencesSecret(&skillList.Items[i], obj.GetName()) {
			reqs = append(reqs, r.requestsForSkill(ctx, &skillList.Items[i])...)
		}
	}
	return reqs
}
