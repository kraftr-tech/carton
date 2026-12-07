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
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
	report "github.com/kraftr-tech/carton/internal/validation"
)

func TestResolveForCatalog_ValidationGate(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat"}}

	pending := makeUnvalidatedSkill("pending", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
	invalidSkill := makeUnvalidatedSkill("broken", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
	invalidSkill.Status.Versions = []v1alpha1.SkillVersionStatus{{
		Version: "1.0.0", Image: testDigestA, State: SkillVersionInvalid,
		Reason: reasonInvalidSkill, Message: "missing SKILL.md",
	}}
	// A result recorded for another digest (version removed then re-added) is ignored.
	stale := makeUnvalidatedSkill("stale", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestB})
	stale.Status.Versions = []v1alpha1.SkillVersionStatus{{
		Version: "1.0.0", Image: testDigestA, State: SkillVersionValidated, SkillName: "stale",
	}}
	skills := map[string]*v1alpha1.Skill{
		"pending": pending,
		"broken":  invalidSkill,
		"stale":   stale,
		"good":    makeSkill("good", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
	}
	maxOne := int32(1)
	catalog.Spec.MaxSkills = &maxOne
	bindings := []v1alpha1.SkillBinding{
		makeBinding("b-pending", "pending", "1.0.0", t0, "cat"),
		makeBinding("b-broken", "broken", "1.0.0", t0, "cat"),
		makeBinding("b-stale", "stale", "1.0.0", t0, "cat"),
		makeBinding("b-good", "good", "1.0.0", t0.Add(time.Minute), "cat"),
	}

	res := ResolveForCatalog(catalog, bindings, skills, nil)

	// Unvalidated bindings neither claim the Skill nor consume capacity.
	if len(res.Accepted) != 1 || res.Accepted[0].SkillName != "good" || res.Accepted[0].FrontmatterName != "good" {
		t.Fatalf("accepted = %+v, want only good", res.Accepted)
	}
	if len(res.AwaitingValidation) != 2 {
		t.Fatalf("awaiting = %+v, want pending and stale", res.AwaitingValidation)
	}
	if len(res.Invalid) != 1 || res.Invalid[0].BindingName != "b-broken" || res.Invalid[0].Reason != reasonInvalidSkill {
		t.Fatalf("invalid = %+v", res.Invalid)
	}
}

func TestResolveForCatalog_NameCollision(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "cat"}}

	first := makeSkill("hello-carton", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
	second := makeUnvalidatedSkill("hello-carton2",
		v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA},
		v1alpha1.SkillVersion{Version: "1.1.0", Image: testDigestB})
	second.Status.Versions = []v1alpha1.SkillVersionStatus{
		{Version: "1.0.0", Image: testDigestA, State: SkillVersionValidated, SkillName: "hello-carton"},
		{Version: "1.1.0", Image: testDigestB, State: SkillVersionValidated, SkillName: "hello-carton2"},
	}
	skills := map[string]*v1alpha1.Skill{"hello-carton": first, "hello-carton2": second}

	for _, tt := range []struct {
		version      string
		wantAccepted int
	}{
		{"1.0.0", 1},
		{"1.1.0", 2},
	} {
		t.Run(tt.version, func(t *testing.T) {
			bindings := []v1alpha1.SkillBinding{
				makeBinding("b-second", "hello-carton2", tt.version, t0.Add(time.Minute), "cat"),
				makeBinding("b-first", "hello-carton", "1.0.0", t0, "cat"),
			}
			res := ResolveForCatalog(catalog, bindings, skills, nil)
			if len(res.Accepted) != tt.wantAccepted || res.Accepted[0].SkillName != "hello-carton" {
				t.Fatalf("accepted = %+v", res.Accepted)
			}
			if tt.wantAccepted == 2 {
				if len(res.NameCollisions) != 0 {
					t.Fatalf("unexpected collisions %+v", res.NameCollisions)
				}
				return
			}
			want := NameCollisionDetail{
				BindingName: "b-second", SkillName: "hello-carton2", Version: "1.0.0",
				FrontmatterName: "hello-carton", WinningSkill: "hello-carton", WinningBinding: "b-first",
			}
			if len(res.NameCollisions) != 1 || res.NameCollisions[0] != want {
				t.Fatalf("collisions = %+v, want %+v", res.NameCollisions, want)
			}
		})
	}
}

func TestValidationFor(t *testing.T) {
	s := makeUnvalidatedSkill("s", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
	s.Status.Versions = []v1alpha1.SkillVersionStatus{{Version: "1.0.0", Image: testDigestA, State: SkillVersionValidated}}
	if got := ValidationFor(s, "1.0.0", testDigestA); got != nil {
		t.Fatalf("Validated without skillName = %+v, want nil", got)
	}
	s.Status.Versions[0].SkillName = "s"
	if got := ValidationFor(s, "1.0.0", testDigestA); got == nil || got.SkillName != "s" {
		t.Fatalf("got %+v", got)
	}
	if got := ValidationFor(s, "1.0.0", testDigestB); got != nil {
		t.Fatalf("other digest = %+v, want nil", got)
	}
}

func TestValidationJobName(t *testing.T) {
	long := strings.Repeat("a", 63)
	name := validationJobName(long, "1.0.0", testDigestA, "carton-server:dev")
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		t.Fatalf("%q: %v", name, errs)
	}
	if name != validationJobName(long, "1.0.0", testDigestA, "carton-server:dev") {
		t.Fatal("name is not stable")
	}
	if name == validationJobName(long, "1.0.0", testDigestA, "carton-server:v2") {
		t.Fatal("validator change must change the Job name")
	}
}

func TestBuildValidationJob(t *testing.T) {
	skill := makeSkill("sql-review", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
	skill.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "ghcr"}}
	job := buildValidationJob(skill, skill.Spec.Versions[0], "j", "carton-server:dev")

	pod := job.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("service account token must not be mounted")
	}
	if pod.RestartPolicy != corev1.RestartPolicyNever || len(pod.ImagePullSecrets) != 1 || pod.ImagePullSecrets[0].Name != "ghcr" {
		t.Fatalf("pod spec = %+v", pod)
	}
	c := pod.Containers[0]
	if c.Image != "carton-server:dev" || c.Args[0] != "validate" || c.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Fatalf("container = %+v", c)
	}
	if c.VolumeMounts[0].MountPath != "/skills/sql-review" || pod.Volumes[0].Image.Reference != testDigestA {
		t.Fatalf("mount = %+v, volume = %+v", c.VolumeMounts, pod.Volumes)
	}
	if job.Labels[ManagedByLabel] != ManagedByValue || job.Spec.Template.Labels[ManagedByLabel] != ManagedByValue {
		t.Fatal("Job and pod must carry the managed-by label for the cache")
	}
	if p := job.Spec.PodFailurePolicy; p == nil || len(p.Rules) != 1 ||
		p.Rules[0].Action != batchv1.PodFailurePolicyActionIgnore ||
		p.Rules[0].OnPodConditions[0].Type != corev1.DisruptionTarget {
		t.Fatalf("podFailurePolicy = %+v", job.Spec.PodFailurePolicy)
	}
}

func terminatedPod(msg string, exit int32) corev1.Pod {
	return corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		Name:  validationContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: msg}},
	}}}}
}

func encodeReport(t *testing.T, r report.Report) string {
	t.Helper()
	b, err := report.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestConcludeValidation(t *testing.T) {
	running := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j"}}
	failed := func(reason string) *batchv1.Job {
		return &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: reason,
		}}}}
	}
	pullBackOff := corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		Name:  validationContainerName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}},
	}}}}

	tests := []struct {
		name       string
		job        *batchv1.Job
		pods       []corev1.Pod
		wantDone   bool
		wantState  string
		wantReason string
		wantName   string
	}{
		{
			name: "validated", job: running,
			pods:     []corev1.Pod{terminatedPod(encodeReport(t, report.Report{Skills: []report.Loaded{{MountName: "s", Name: "sql-review"}}}), 0)},
			wantDone: true, wantState: SkillVersionValidated, wantName: "sql-review",
		},
		{
			name: "invalid frontmatter", job: running,
			pods: []corev1.Pod{terminatedPod(encodeReport(t, report.Report{Quarantined: []report.Quarantined{{
				MountName: "s", Reason: "invalid_skill", Detail: "bad name",
			}}}), 0)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonInvalidSkill,
		},
		{
			name: "limit exceeded", job: running,
			pods: []corev1.Pod{terminatedPod(encodeReport(t, report.Report{Quarantined: []report.Quarantined{{
				MountName: "s", Reason: "limit_exceeded",
			}}}), 0)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonLimitExceeded,
		},
		{
			name: "loader error", job: running,
			pods:     []corev1.Pod{terminatedPod(encodeReport(t, report.Report{Error: "boom"}), 1)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonValidationError,
		},
		{
			name: "empty image", job: running,
			pods:     []corev1.Pod{terminatedPod(encodeReport(t, report.Report{}), 0)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonInvalidSkill,
		},
		{
			name: "untrusted skill name", job: running,
			pods:     []corev1.Pod{terminatedPod(encodeReport(t, report.Report{Skills: []report.Loaded{{MountName: "s", Name: "Not Valid"}}}), 0)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonValidationError,
		},
		{
			name: "image pull pending", job: running, pods: []corev1.Pod{pullBackOff},
			wantState: SkillVersionPending, wantReason: reasonValidationRunning,
		},
		{
			name: "deadline exceeded before start", job: failed(batchv1.JobReasonDeadlineExceeded), pods: []corev1.Pod{pullBackOff},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonImagePullFailed,
		},
		{
			name: "deadline exceeded without any pod (quota)", job: failed(batchv1.JobReasonDeadlineExceeded),
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonValidationNotScheduled,
		},
		{
			name: "deadline exceeded with an unschedulable pod", job: failed(batchv1.JobReasonDeadlineExceeded),
			pods: []corev1.Pod{{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/1 nodes are available",
			}}}}},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonValidationNotScheduled,
		},
		{
			name: "validator crashed", job: failed(batchv1.JobReasonBackoffLimitExceeded), pods: []corev1.Pod{terminatedPod("panic", 2)},
			wantDone: true, wantState: SkillVersionInvalid, wantReason: reasonValidationError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, done := concludeValidation(tt.job, tt.pods)
			if done != tt.wantDone || got.State != tt.wantState || got.Reason != tt.wantReason || got.SkillName != tt.wantName {
				t.Fatalf("got done=%v %+v", done, got)
			}
		})
	}
}

func TestNeedsValidation(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	r := &SkillReconciler{ServerImage: "v2"}
	at := func(d time.Duration) *metav1.Time { return &metav1.Time{Time: now.Add(-d)} }
	pullFailed := func(d time.Duration) v1alpha1.SkillVersionStatus {
		return v1alpha1.SkillVersionStatus{State: SkillVersionInvalid, Reason: reasonImagePullFailed, Validator: "v2", LastValidated: at(d)}
	}

	tests := []struct {
		name       string
		prev       v1alpha1.SkillVersionStatus
		hasPrev    bool
		referenced bool
		wantNeeds  bool
		wantRetry  time.Duration
	}{
		{name: "no result, unreferenced", wantNeeds: true},
		{name: "no result, referenced", referenced: true, wantNeeds: true},
		{name: "pending, unreferenced", hasPrev: true, wantNeeds: true, prev: v1alpha1.SkillVersionStatus{State: SkillVersionPending}},
		{name: "validated", hasPrev: true, referenced: true, prev: v1alpha1.SkillVersionStatus{State: SkillVersionValidated, SkillName: "s", Validator: "v2"}},
		{
			name: "older validator, referenced", hasPrev: true, referenced: true, wantNeeds: true,
			prev: v1alpha1.SkillVersionStatus{State: SkillVersionValidated, SkillName: "s", Validator: "v1"},
		},
		{
			name: "older validator, unreferenced", hasPrev: true,
			prev: v1alpha1.SkillVersionStatus{State: SkillVersionValidated, SkillName: "s", Validator: "v1"},
		},
		{name: "invalid is final", hasPrev: true, referenced: true, prev: v1alpha1.SkillVersionStatus{State: SkillVersionInvalid, Reason: reasonInvalidSkill, Validator: "v2"}},
		{name: "recent pull failure", hasPrev: true, referenced: true, prev: pullFailed(time.Minute), wantRetry: 9 * time.Minute},
		{name: "old pull failure, referenced", hasPrev: true, referenced: true, prev: pullFailed(time.Hour), wantNeeds: true},
		{name: "old pull failure, unreferenced", hasPrev: true, prev: pullFailed(time.Hour)},
		{
			name: "old scheduling failure, referenced", hasPrev: true, referenced: true, wantNeeds: true,
			prev: v1alpha1.SkillVersionStatus{State: SkillVersionInvalid, Reason: reasonValidationNotScheduled, Validator: "v2", LastValidated: at(time.Hour)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needs, retry := r.needsValidation(tt.prev, tt.hasPrev, tt.referenced, now)
			if needs != tt.wantNeeds || retry != tt.wantRetry {
				t.Fatalf("needs=%v retry=%v, want %v %v", needs, retry, tt.wantNeeds, tt.wantRetry)
			}
		})
	}
}
