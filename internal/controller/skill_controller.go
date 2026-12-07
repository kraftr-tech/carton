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
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	// activeValidationRequeue polls running validation Jobs so image pull
	// errors surface in Skill.status before the Job deadline.
	activeValidationRequeue = 15 * time.Second
	// imagePullRetryInterval is how long an ImagePullFailed result is kept
	// before the version is validated again (registry outage, credentials
	// fixed in a Secret).
	imagePullRetryInterval = 10 * time.Minute
	// maxConcurrentValidations bounds the validation Jobs running at once for
	// one Skill, so publishing many versions does not start a burst of pods.
	maxConcurrentValidations = 3
)

// SkillReconciler validates bound Skill versions in short-lived Jobs before
// any SkillCatalog mounts them, and records the outcome on Skill.status.
type SkillReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	ServerImage string
	// Now returns the current time; defaults to time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skills;skillbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.kraftr.tech,resources=skills/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile runs one validation Job per declared (Skill, version) that has no
// current result, records finished results on Skill.status.versions and
// deletes Jobs that are no longer needed. Referenced versions go first, and
// only referenced versions are revalidated (new validator, image pull retry).
func (r *SkillReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var skill v1alpha1.Skill
	if err := r.Get(ctx, req.NamespacedName, &skill); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var bindingList v1alpha1.SkillBindingList
	if err := r.List(ctx, &bindingList, client.InNamespace(skill.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	referenced := make(map[string]struct{})
	for _, b := range bindingList.Items {
		if b.Spec.SkillRef.Name == skill.Name {
			referenced[b.Spec.SkillRef.Version] = struct{}{}
		}
	}

	secretsByName, err := listSkillPullSecrets(ctx, r.Client, skill.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	var jobList batchv1.JobList
	if err := r.List(ctx, &jobList,
		client.InNamespace(skill.Namespace),
		client.MatchingLabels{ManagedByLabel: ManagedByValue, validationSkillLabel: skill.Name},
	); err != nil {
		return ctrl.Result{}, err
	}
	jobsByName := make(map[string]*batchv1.Job, len(jobList.Items))
	for i := range jobList.Items {
		jobsByName[jobList.Items[i].Name] = &jobList.Items[i]
	}

	now := r.now()
	previous := make(map[string]v1alpha1.SkillVersionStatus, len(skill.Status.Versions))
	for _, vs := range skill.Status.Versions {
		previous[vs.Version] = vs
	}

	var (
		versions   []v1alpha1.SkillVersionStatus
		wantedJobs = make(map[string]struct{})
		requeue    time.Duration
		concluded  []v1alpha1.SkillVersionStatus
	)
	setRequeue := func(d time.Duration) {
		if d > 0 && (requeue == 0 || d < requeue) {
			requeue = d
		}
	}

	// Validate referenced versions first; keep spec order otherwise.
	specVersions := slices.Clone(skill.Spec.Versions)
	slices.SortStableFunc(specVersions, func(a, b v1alpha1.SkillVersion) int {
		_, ra := referenced[a.Version]
		_, rb := referenced[b.Version]
		switch {
		case ra && !rb:
			return -1
		case rb && !ra:
			return 1
		}
		return 0
	})

	running := 0
	for _, job := range jobsByName {
		if job.DeletionTimestamp.IsZero() &&
			jobCondition(job, batchv1.JobComplete) == nil && jobCondition(job, batchv1.JobFailed) == nil {
			running++
		}
	}

	for _, sv := range specVersions {
		prev, hasPrev := previous[sv.Version]
		if hasPrev && prev.Image != sv.Image {
			hasPrev = false
		}
		_, isReferenced := referenced[sv.Version]

		needs, retryIn := r.needsValidation(prev, hasPrev, isReferenced, now)
		setRequeue(retryIn)
		if !needs {
			if hasPrev {
				versions = append(versions, prev)
			}
			continue
		}

		// Keep a Validated result mountable while it is revalidated.
		current := v1alpha1.SkillVersionStatus{Version: sv.Version, Image: sv.Image, State: SkillVersionPending}
		if hasPrev && prev.State == SkillVersionValidated {
			current = prev
		}

		if credErr := CheckSkillPullCredentials(&skill, sv.Image, secretsByName); credErr != nil {
			if current.State == SkillVersionPending {
				current.Reason = reasonMissingPullCreds
				current.Message = credErr.Error()
			}
			versions = append(versions, current)
			continue
		}

		jobName := validationJobName(skill.Name, sv.Version, sv.Image, r.ServerImage)
		wantedJobs[jobName] = struct{}{}
		job := jobsByName[jobName]
		if job != nil && !job.DeletionTimestamp.IsZero() {
			// A previous Job with the same name is being deleted.
			setRequeue(time.Second)
			versions = append(versions, current)
			continue
		}
		if job == nil {
			if running >= maxConcurrentValidations {
				if current.State == SkillVersionPending {
					current.Reason = reasonValidationQueued
					current.Message = fmt.Sprintf("waiting for one of %d running validation Jobs of Skill %s to finish",
						running, skill.Name)
				}
				versions = append(versions, current)
				setRequeue(activeValidationRequeue)
				continue
			}
			running++
			job, err = r.createValidationJob(ctx, &skill, sv, jobName)
			if err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("created skill validation Job", "job", jobName, "version", sv.Version)
		}

		var pods corev1.PodList
		if err := r.List(ctx, &pods,
			client.InNamespace(skill.Namespace),
			client.MatchingLabels{batchv1.JobNameLabel: job.Name},
		); err != nil {
			return ctrl.Result{}, err
		}

		outcome, done := concludeValidation(job, pods.Items)
		if done {
			outcome.Version = sv.Version
			outcome.Image = sv.Image
			outcome.Validator = r.ServerImage
			outcome.LastValidated = &metav1.Time{Time: now}
			versions = append(versions, outcome)
			concluded = append(concluded, outcome)
			// The Job is deleted below once the result is persisted.
			delete(wantedJobs, jobName)
			if retriedValidationFailure(outcome.Reason) {
				setRequeue(imagePullRetryInterval)
			}
			continue
		}
		if current.State == SkillVersionPending {
			current.Reason = reasonValidationRunning
			current.Message = outcome.Message
		}
		versions = append(versions, current)
		setRequeue(activeValidationRequeue)
	}

	slices.SortFunc(versions, func(a, b v1alpha1.SkillVersionStatus) int { return cmp.Compare(a.Version, b.Version) })

	newStatus := v1alpha1.SkillStatus{
		ObservedGeneration: skill.Generation,
		Versions:           versions,
		Validated:          validatedSummary(versions),
	}
	if !equality.Semantic.DeepEqual(skill.Status, newStatus) {
		skill.Status = newStatus
		if err := r.Status().Update(ctx, &skill); err != nil {
			return ctrl.Result{}, err
		}
		for _, vs := range concluded {
			r.recordOutcome(&skill, vs)
		}
	}

	for name, job := range jobsByName {
		if _, ok := wantedJobs[name]; ok || !job.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{RequeueAfter: requeue}, nil
}

// needsValidation reports whether a version with the given previous result
// must be (re)validated, and when an ImagePullFailed result becomes due.
// Every declared version is validated once; results from an older validator
// and image pull failures are only revisited for referenced versions, so an
// operator upgrade or a stale unbound digest does not start a burst of Jobs.
func (r *SkillReconciler) needsValidation(
	prev v1alpha1.SkillVersionStatus,
	hasPrev, referenced bool,
	now time.Time,
) (bool, time.Duration) {
	switch {
	case !hasPrev, prev.State == SkillVersionPending:
		return true, 0
	case prev.State == SkillVersionValidated && prev.SkillName == "":
		return true, 0
	case !referenced:
		return false, 0
	case prev.Validator != r.ServerImage:
		return true, 0
	case prev.State == SkillVersionInvalid && retriedValidationFailure(prev.Reason):
		if prev.LastValidated == nil {
			return true, 0
		}
		due := prev.LastValidated.Add(imagePullRetryInterval)
		if !now.Before(due) {
			return true, 0
		}
		return false, due.Sub(now)
	default:
		return false, 0
	}
}

// retriedValidationFailure reports whether an Invalid reason says nothing about
// the skill itself (the pod never ran), so the version is validated again
// every imagePullRetryInterval while it is referenced.
func retriedValidationFailure(reason string) bool {
	return reason == reasonImagePullFailed || reason == reasonValidationNotScheduled
}

func (r *SkillReconciler) recordOutcome(skill *v1alpha1.Skill, vs v1alpha1.SkillVersionStatus) {
	if r.Recorder == nil {
		return
	}
	if vs.State == SkillVersionValidated {
		r.Recorder.Eventf(skill, nil, corev1.EventTypeNormal, "Validated", "Validate",
			"version %s validated as skill %q", vs.Version, vs.SkillName)
		return
	}
	r.Recorder.Eventf(skill, nil, corev1.EventTypeWarning, vs.Reason, "Validate",
		"version %s is invalid: %s", vs.Version, vs.Message)
}

func (r *SkillReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *SkillReconciler) createValidationJob(
	ctx context.Context,
	skill *v1alpha1.Skill,
	sv v1alpha1.SkillVersion,
	name string,
) (*batchv1.Job, error) {
	job := buildValidationJob(skill, sv, name, r.ServerImage)
	if err := controllerutil.SetControllerReference(skill, job, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// The cache has not observed our own create yet.
			if err := r.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: job.Name}, job); err != nil {
				return nil, err
			}
			return job, nil
		}
		return nil, err
	}
	return job, nil
}

// SetupWithManager registers the SkillReconciler and its watches with mgr.
func (r *SkillReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Skill{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Watches(
			&v1alpha1.SkillBinding{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
				b, ok := obj.(*v1alpha1.SkillBinding)
				if !ok {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: b.Namespace, Name: b.Spec.SkillRef.Name,
				}}}
			}),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		// Validation pods report before their Job status is updated.
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
				skillName := obj.GetLabels()[validationSkillLabel]
				if skillName == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: obj.GetNamespace(), Name: skillName,
				}}}
			}),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForSecret),
		).
		Named("skill").
		Complete(r)
}

func (r *SkillReconciler) requestsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	var skillList v1alpha1.SkillList
	if err := r.List(ctx, &skillList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing Skills for Secret watch", "secret", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range skillList.Items {
		if skillReferencesSecret(&skillList.Items[i], obj.GetName()) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&skillList.Items[i])})
		}
	}
	return reqs
}

// skillSpecOrValidationChanged passes Skill events that change what a catalog
// or binding can resolve: the spec (generation) or the validation results.
func skillSpecOrValidationChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldS, okOld := e.ObjectOld.(*v1alpha1.Skill)
			newS, okNew := e.ObjectNew.(*v1alpha1.Skill)
			if !okOld || !okNew {
				return true
			}
			return oldS.Generation != newS.Generation ||
				!equality.Semantic.DeepEqual(oldS.Status.Versions, newS.Status.Versions)
		},
	}
}

func validatedSummary(versions []v1alpha1.SkillVersionStatus) string {
	if len(versions) == 0 {
		return ""
	}
	n := 0
	for _, vs := range versions {
		if vs.State == SkillVersionValidated {
			n++
		}
	}
	return fmt.Sprintf("%d/%d", n, len(versions))
}
