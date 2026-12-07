//go:build integration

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
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
	"github.com/kraftr-tech/carton/internal/validation"
)

const (
	imgHello  = "ghcr.io/acme/skills/hello@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	imgDupV1  = "ghcr.io/acme/skills/hello2@sha256:5555555555555555555555555555555555555555555555555555555555555555"
	imgDupV2  = "ghcr.io/acme/skills/hello2@sha256:6666666666666666666666666666666666666666666666666666666666666666"
	imgBroken = "ghcr.io/acme/skills/broken@sha256:7777777777777777777777777777777777777777777777777777777777777777"
)

// fakeReports maps a skill image to the report its simulated validation pod
// writes. Images without an entry validate as a skill named after the Skill.
var fakeReports sync.Map

// fakeHanging lists images whose validation pod never starts.
var fakeHanging sync.Map

// runFakeValidator plays kubelet for validation Jobs: it creates one pod per
// Job and records a terminated validate container carrying a report.
func runFakeValidator(ctx context.Context) {
	ticker := time.NewTicker(waitInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var jobs batchv1.JobList
		if err := k8sClient.List(ctx, &jobs, client.MatchingLabels{ManagedByLabel: ManagedByValue}); err != nil {
			continue
		}
		for i := range jobs.Items {
			_ = fakeRunJob(ctx, &jobs.Items[i])
		}
	}
}

func fakeRunJob(ctx context.Context, job *batchv1.Job) error {
	if !job.DeletionTimestamp.IsZero() {
		return nil
	}
	if _, hang := fakeHanging.Load(job.Annotations[validationImageAnnotation]); hang {
		return nil
	}
	tmpl := job.Spec.Template
	labels := map[string]string{batchv1.JobNameLabel: job.Name}
	for k, v := range tmpl.Labels {
		labels[k] = v
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-run", Namespace: job.Namespace, Labels: labels},
		Spec:       tmpl.Spec,
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}

	image := job.Annotations[validationImageAnnotation]
	r := validation.Report{Skills: []validation.Loaded{{MountName: job.Labels[validationSkillLabel], Name: job.Labels[validationSkillLabel]}}}
	if v, ok := fakeReports.Load(image); ok {
		r = v.(validation.Report)
	}
	msg, err := validation.Encode(r)
	if err != nil {
		return err
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  validationContainerName,
		Image: tmpl.Spec.Containers[0].Image,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: string(msg)}},
	}}
	return k8sClient.Status().Update(ctx, pod)
}

func getBindingTarget(ctx context.Context, ns, name string) (v1alpha1.CatalogBindingStatus, error) {
	var b v1alpha1.SkillBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &b); err != nil {
		return v1alpha1.CatalogBindingStatus{}, err
	}
	if len(b.Status.CatalogStatuses) != 1 {
		return v1alpha1.CatalogBindingStatus{}, fmt.Errorf("catalogStatuses = %+v", b.Status.CatalogStatuses)
	}
	return b.Status.CatalogStatuses[0], nil
}

func TestSkillValidationJobsGateMounting(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	fakeReports.Store(imgDupV1, validation.Report{Skills: []validation.Loaded{{MountName: "hello-carton2", Name: "hello-carton"}}})
	fakeReports.Store(imgDupV2, validation.Report{Skills: []validation.Loaded{{MountName: "hello-carton2", Name: "hello-carton2"}}})
	fakeReports.Store(imgBroken, validation.Report{QuarantinedCount: 1, Quarantined: []validation.Quarantined{{
		MountName: "broken", Reason: "invalid_skill", Detail: "SKILL.md: missing frontmatter",
	}}})

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "hello-carton", Namespace: ns},
		Spec:       v1alpha1.SkillSpec{Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgHello}}},
	})
	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "hello-carton2", Namespace: ns},
		Spec: v1alpha1.SkillSpec{Versions: []v1alpha1.SkillVersion{
			{Version: "1.0.0", Image: imgDupV1},
			{Version: "1.1.0", Image: imgDupV2},
		}},
	})
	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "broken", Namespace: ns},
		Spec:       v1alpha1.SkillSpec{Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: imgBroken}}},
	})
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "vcat", Namespace: ns}})

	bind := func(name, skill, version string) {
		t.Helper()
		mustCreate(t, &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: skill, Version: version},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "vcat"}},
			},
		})
	}
	bind("hello", "hello-carton", "1.0.0")
	eventually(t, "hello Bound", func() error {
		cs, err := getBindingTarget(ctx, ns, "hello")
		if err != nil {
			return err
		}
		if cs.State != StateBound {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
	// Ensure the later bindings sort after "hello" by creationTimestamp.
	time.Sleep(1100 * time.Millisecond)
	bind("hello2", "hello-carton2", "1.0.0")
	bind("broken", "broken", "1.0.0")

	// Every declared version is validated, bound or not, with one Job per version.
	eventually(t, "hello-carton2 versions Validated", func() error {
		var s v1alpha1.Skill
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "hello-carton2"}, &s); err != nil {
			return err
		}
		if len(s.Status.Versions) != 2 || s.Status.Validated != "2/2" {
			return fmt.Errorf("status = %+v", s.Status)
		}
		v1, v2 := s.Status.Versions[0], s.Status.Versions[1]
		if v1.Version != "1.0.0" || v1.State != SkillVersionValidated || v1.SkillName != "hello-carton" ||
			v1.Validator != testServerImage || v1.LastValidated == nil {
			return fmt.Errorf("1.0.0 = %+v", v1)
		}
		if v2.Version != "1.1.0" || v2.State != SkillVersionValidated || v2.SkillName != "hello-carton2" {
			return fmt.Errorf("1.1.0 (unbound) = %+v", v2)
		}
		return nil
	})
	eventually(t, "broken 1.0.0 Invalid", func() error {
		var s v1alpha1.Skill
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "broken"}, &s); err != nil {
			return err
		}
		if len(s.Status.Versions) != 1 || s.Status.Versions[0].State != SkillVersionInvalid ||
			s.Status.Versions[0].Reason != reasonInvalidSkill || s.Status.Validated != "0/1" {
			return fmt.Errorf("status = %+v", s.Status)
		}
		return nil
	})

	eventually(t, "hello2 NameCollision", func() error {
		cs, err := getBindingTarget(ctx, ns, "hello2")
		if err != nil {
			return err
		}
		if cs.State != StateNameCollision || !strings.Contains(cs.Message, "hello-carton") {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
	eventually(t, "broken InvalidSkill", func() error {
		cs, err := getBindingTarget(ctx, ns, "broken")
		if err != nil {
			return err
		}
		if cs.State != StateInvalidSkill || !strings.Contains(cs.Message, "missing frontmatter") {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
	eventually(t, "catalog serves only hello-carton and is Degraded", func() error {
		var c v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "vcat"}, &c); err != nil {
			return err
		}
		if len(c.Status.BoundSkills) != 1 || c.Status.BoundSkills[0].Name != "hello-carton" ||
			c.Status.BoundSkills[0].SkillName != "hello-carton" {
			return fmt.Errorf("boundSkills = %+v", c.Status.BoundSkills)
		}
		cond := apimeta.FindStatusCondition(c.Status.Conditions, ConditionDegraded)
		if cond == nil || cond.Status != metav1.ConditionTrue ||
			(cond.Reason != reasonInvalidSkill && cond.Reason != reasonNameCollision) {
			return fmt.Errorf("Degraded = %+v", cond)
		}
		return nil
	})

	// Finished validation Jobs are cleaned up once their result is recorded.
	eventually(t, "validation Jobs deleted", func() error {
		var jobs batchv1.JobList
		if err := k8sClient.List(ctx, &jobs, client.InNamespace(ns)); err != nil {
			return err
		}
		for _, j := range jobs.Items {
			if j.DeletionTimestamp.IsZero() {
				return fmt.Errorf("job %s still present", j.Name)
			}
		}
		return nil
	})

	// Moving to a version with a distinct frontmatter.name resolves the collision.
	var b v1alpha1.SkillBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "hello2"}, &b); err != nil {
		t.Fatal(err)
	}
	b.Spec.SkillRef.Version = "1.1.0"
	if err := k8sClient.Update(ctx, &b); err != nil {
		t.Fatal(err)
	}
	eventually(t, "hello2 Bound at 1.1.0", func() error {
		cs, err := getBindingTarget(ctx, ns, "hello2")
		if err != nil {
			return err
		}
		if cs.State != StateBound {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
	eventually(t, "catalog serves both hello skills", func() error {
		var c v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "vcat"}, &c); err != nil {
			return err
		}
		if len(c.Status.BoundSkills) != 2 {
			return fmt.Errorf("boundSkills = %+v", c.Status.BoundSkills)
		}
		cond := apimeta.FindStatusCondition(c.Status.Conditions, ConditionDegraded)
		if cond == nil || cond.Reason != reasonInvalidSkill {
			return fmt.Errorf("Degraded = %+v", cond)
		}
		return nil
	})
}

func TestSkillValidationConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	var versions []v1alpha1.SkillVersion
	for i := 1; i <= maxConcurrentValidations+2; i++ {
		img := fmt.Sprintf("ghcr.io/acme/skills/slow@sha256:%064x", 0xabc000+i)
		fakeHanging.Store(img, struct{}{})
		versions = append(versions, v1alpha1.SkillVersion{Version: fmt.Sprintf("1.%d.0", i), Image: img})
	}
	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "slow", Namespace: ns},
		Spec:       v1alpha1.SkillSpec{Versions: versions},
	})
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &v1alpha1.Skill{ObjectMeta: metav1.ObjectMeta{Name: "slow", Namespace: ns}})
	})

	eventually(t, "validation Jobs capped and the rest queued", func() error {
		var jobs batchv1.JobList
		if err := k8sClient.List(ctx, &jobs, client.InNamespace(ns)); err != nil {
			return err
		}
		if len(jobs.Items) != maxConcurrentValidations {
			return fmt.Errorf("jobs = %d, want %d", len(jobs.Items), maxConcurrentValidations)
		}
		var s v1alpha1.Skill
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "slow"}, &s); err != nil {
			return err
		}
		queued := 0
		for _, vs := range s.Status.Versions {
			if vs.State != SkillVersionPending {
				return fmt.Errorf("version %s = %+v", vs.Version, vs)
			}
			if vs.Reason == reasonValidationQueued {
				queued++
			}
		}
		if len(s.Status.Versions) != len(versions) || queued != 2 || s.Status.Validated != "0/5" {
			return fmt.Errorf("status = %+v", s.Status)
		}
		return nil
	})
}

// TestUpgradeKeepsServingWhileValidating covers V2: moving a binding to a
// version whose validation has not finished keeps the mounted version.
func TestUpgradeKeepsServingWhileValidating(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	imgSlow := "ghcr.io/acme/skills/slow@sha256:8888888888888888888888888888888888888888888888888888888888888888"
	fakeHanging.Store(imgSlow, true)
	defer fakeHanging.Delete(imgSlow)

	mustCreate(t, &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "slow", Namespace: ns},
		Spec: v1alpha1.SkillSpec{Versions: []v1alpha1.SkillVersion{
			{Version: "1.0.0", Image: imgHello},
			{Version: "2.0.0", Image: imgSlow},
		}},
	})
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "ucat", Namespace: ns}})
	mustCreate(t, &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "pin", Namespace: ns},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: "slow", Version: "1.0.0"},
			CatalogRefs: []v1alpha1.CatalogReference{{Name: "ucat"}},
		},
	})
	eventually(t, "1.0.0 Bound", func() error {
		cs, err := getBindingTarget(ctx, ns, "pin")
		if err != nil {
			return err
		}
		if cs.State != StateBound {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})

	var b v1alpha1.SkillBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "pin"}, &b); err != nil {
		t.Fatal(err)
	}
	b.Spec.SkillRef.Version = "2.0.0"
	if err := k8sClient.Update(ctx, &b); err != nil {
		t.Fatal(err)
	}

	eventually(t, "1.0.0 retained while 2.0.0 validates", func() error {
		cs, err := getBindingTarget(ctx, ns, "pin")
		if err != nil {
			return err
		}
		if cs.State != StateAwaitingValidation || !strings.Contains(cs.Message, "catalog ucat keeps serving slow@1.0.0") {
			return fmt.Errorf("target = %+v", cs)
		}
		var cat v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "ucat"}, &cat); err != nil {
			return err
		}
		if len(cat.Status.BoundSkills) != 1 || cat.Status.BoundSkills[0].Version != "1.0.0" ||
			!cat.Status.BoundSkills[0].Retained || cat.Status.BoundSkills[0].RetainedReason != StateAwaitingValidation {
			return fmt.Errorf("boundSkills = %+v", cat.Status.BoundSkills)
		}
		// Waiting for validation is progress, not degradation.
		if deg := apimeta.FindStatusCondition(cat.Status.Conditions, ConditionDegraded); deg == nil || deg.Status != metav1.ConditionFalse {
			return fmt.Errorf("degraded = %+v", deg)
		}
		return nil
	})

	// Validation completes: 2.0.0 replaces 1.0.0.
	fakeHanging.Delete(imgSlow)
	eventually(t, "2.0.0 Bound", func() error {
		cs, err := getBindingTarget(ctx, ns, "pin")
		if err != nil {
			return err
		}
		if cs.State != StateBound || !strings.Contains(cs.Message, "slow@2.0.0") {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
}

// TestNameTakeoverEmitsIdentityEvent covers B7/P5: when the Skill serving a
// skill:// name is unbound, the binding waiting on a NameCollision takes the
// name and the catalog emits a Warning Event naming both Skills.
func TestNameTakeoverEmitsIdentityEvent(t *testing.T) {
	ctx := context.Background()
	ns := newTestNamespace(t)

	imgFirst := "ghcr.io/acme/skills/first@sha256:9999999999999999999999999999999999999999999999999999999999999991"
	imgSecond := "ghcr.io/acme/skills/second@sha256:9999999999999999999999999999999999999999999999999999999999999992"
	for _, img := range []string{imgFirst, imgSecond} {
		fakeReports.Store(img, validation.Report{Skills: []validation.Loaded{{MountName: "x", Name: "shared"}}})
	}
	for name, img := range map[string]string{"first": imgFirst, "second": imgSecond} {
		mustCreate(t, &v1alpha1.Skill{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha1.SkillSpec{Versions: []v1alpha1.SkillVersion{{Version: "1.0.0", Image: img}}},
		})
	}
	mustCreate(t, &v1alpha1.SkillCatalog{ObjectMeta: metav1.ObjectMeta{Name: "ncat", Namespace: ns}})
	bind := func(name string) {
		t.Helper()
		mustCreate(t, &v1alpha1.SkillBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.SkillBindingSpec{
				SkillRef:    v1alpha1.SkillReference{Name: name, Version: "1.0.0"},
				CatalogRefs: []v1alpha1.CatalogReference{{Name: "ncat"}},
			},
		})
	}
	bind("first")
	eventually(t, "first Bound", func() error {
		cs, err := getBindingTarget(ctx, ns, "first")
		if err != nil {
			return err
		}
		if cs.State != StateBound {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})
	bind("second")
	eventually(t, "second NameCollision", func() error {
		cs, err := getBindingTarget(ctx, ns, "second")
		if err != nil {
			return err
		}
		if cs.State != StateNameCollision {
			return fmt.Errorf("target = %+v", cs)
		}
		return nil
	})

	if err := k8sClient.Delete(ctx, &v1alpha1.SkillBinding{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: ns}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "SkillIdentityChanged event", func() error {
		var evList eventsv1.EventList
		if err := k8sClient.List(ctx, &evList, client.InNamespace(ns)); err != nil {
			return err
		}
		for _, ev := range evList.Items {
			if ev.Regarding.Kind == "SkillCatalog" && ev.Regarding.Name == "ncat" &&
				ev.Type == corev1.EventTypeWarning && ev.Reason == reasonSkillIdentityChanged &&
				strings.Contains(ev.Note, "skill://shared now served by Skill second@1.0.0") &&
				strings.Contains(ev.Note, "previously by Skill first@1.0.0") {
				return nil
			}
		}
		return fmt.Errorf("no SkillIdentityChanged event among %d events", len(evList.Items))
	})
}
