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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
	"github.com/kraftr-tech/carton/internal/validation"
)

// admissionTestLabel scopes the admission policy bindings to the namespaces
// of the admission tests, so the other integration tests keep exercising the
// resolver on requests the policies would reject.
const admissionTestLabel = "carton.kraftr.tech/admission-test"

// installAdmissionPolicies creates the manifests of config/admission, with
// every binding restricted to namespaces labeled admissionTestLabel.
func installAdmissionPolicies(ctx context.Context, c client.Client) error {
	dir := filepath.Join("..", "..", "config", "admission")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") || strings.HasPrefix(e.Name(), "kustomiz") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
		for {
			var obj unstructured.Unstructured
			if err := dec.Decode(&obj.Object); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				_ = f.Close()
				return fmt.Errorf("%s: %w", e.Name(), err)
			}
			if obj.Object == nil {
				continue
			}
			if obj.GetKind() == "ValidatingAdmissionPolicyBinding" {
				sel := map[string]any{"matchLabels": map[string]any{admissionTestLabel: "true"}}
				if err := unstructured.SetNestedField(obj.Object, sel, "spec", "matchResources", "namespaceSelector"); err != nil {
					_ = f.Close()
					return err
				}
			}
			if err := c.Create(ctx, &obj); err != nil {
				_ = f.Close()
				return fmt.Errorf("%s: create %s %s: %w", e.Name(), obj.GetKind(), obj.GetName(), err)
			}
		}
		_ = f.Close()
	}
	return nil
}

func newAdmissionNamespace(t *testing.T) string {
	t.Helper()
	ns := fmt.Sprintf("carton-adm-%d", nsCounter.Add(1))
	obj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   ns,
		Labels: map[string]string{admissionTestLabel: "true"},
	}}
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create namespace %s: %v", ns, err)
	}
	return ns
}

// eventuallyDenied retries a dry-run of a request until the API server
// rejects it with a message containing want: policies and their params are
// enforced from informers, so they apply shortly after the objects exist.
// The request is then sent for real and must be rejected too.
func eventuallyDenied(t *testing.T, desc, want string, req func(dryRun bool) error) {
	t.Helper()
	eventually(t, desc+" denied", func() error {
		err := req(true)
		if err == nil {
			return errors.New("request admitted")
		}
		if !strings.Contains(err.Error(), want) {
			return fmt.Errorf("unexpected error: %w", err)
		}
		return nil
	})
	err := req(false)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: want rejection containing %q, got %v", desc, want, err)
	}
	if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) && !apierrors.IsConflict(err) {
		t.Fatalf("%s: unexpected status reason: %v", desc, err)
	}
}

// eventuallyAdmitted retries a request until the API server admits it, for
// requests that become valid once a param change reaches the policy informer.
func eventuallyAdmitted(t *testing.T, desc string, req func() error) {
	t.Helper()
	eventually(t, desc+" admitted", req)
}

func dryRunOpts(dryRun bool) []client.DeleteOption {
	if dryRun {
		return []client.DeleteOption{client.DryRunAll}
	}
	return nil
}

func updateOpts(dryRun bool) []client.UpdateOption {
	if dryRun {
		return []client.UpdateOption{client.DryRunAll}
	}
	return nil
}

func createOpts(dryRun bool) []client.CreateOption {
	if dryRun {
		return []client.CreateOption{client.DryRunAll}
	}
	return nil
}

// mutate applies change to a fresh copy of obj and updates it.
func mutate[T client.Object](ctx context.Context, obj T, dryRun bool, change func(T)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		change(obj)
		return k8sClient.Update(ctx, obj, updateOpts(dryRun)...)
	})
}

func admissionSkill(ns, name string, versions ...string) *v1alpha1.Skill {
	s := &v1alpha1.Skill{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	for i, v := range versions {
		s.Spec.Versions = append(s.Spec.Versions, v1alpha1.SkillVersion{
			Version: v,
			Image:   fmt.Sprintf("ghcr.io/acme/skills/%s@sha256:%064x", name, i+1),
		})
	}
	return s
}

func admissionBinding(ns, name, skill, version string, catalogs ...string) *v1alpha1.SkillBinding {
	b := &v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       v1alpha1.SkillBindingSpec{SkillRef: v1alpha1.SkillReference{Name: skill, Version: version}},
	}
	for _, c := range catalogs {
		b.Spec.CatalogRefs = append(b.Spec.CatalogRefs, v1alpha1.CatalogReference{Name: c})
	}
	return b
}

func TestAdmissionSkillInUse(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	skill := admissionSkill(ns, "used", "1.0.0", "1.1.0")
	mustCreate(t, skill)
	mustCreate(t, admissionBinding(ns, "pin", "used", "1.0.0", "cat"))

	eventuallyDenied(t, "delete referenced Skill", "is referenced by SkillBinding pin", func(dryRun bool) error {
		return k8sClient.Delete(ctx, admissionSkill(ns, "used"), dryRunOpts(dryRun)...)
	})
	eventuallyDenied(t, "remove referenced version", "version 1.0.0 of Skill used is referenced by SkillBinding pin",
		func(dryRun bool) error {
			return mutate(ctx, &v1alpha1.Skill{ObjectMeta: skill.ObjectMeta}, dryRun, func(s *v1alpha1.Skill) {
				s.Spec.Versions = s.Spec.Versions[1:]
			})
		})
	// An unreferenced version can be pruned.
	if err := mutate(ctx, &v1alpha1.Skill{ObjectMeta: skill.ObjectMeta}, false, func(s *v1alpha1.Skill) {
		s.Spec.Versions = s.Spec.Versions[:1]
	}); err != nil {
		t.Fatalf("prune unreferenced version: %v", err)
	}
	// A Skill nobody references can be deleted.
	mustCreate(t, admissionSkill(ns, "unused", "1.0.0"))
	if err := k8sClient.Delete(ctx, admissionSkill(ns, "unused")); err != nil {
		t.Fatalf("delete unreferenced Skill: %v", err)
	}

	// Once the binding is gone, the Skill can be deleted.
	if err := k8sClient.Delete(ctx, admissionBinding(ns, "pin", "", "")); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	eventuallyAdmitted(t, "delete Skill after unbinding", func() error {
		err := k8sClient.Delete(ctx, admissionSkill(ns, "used"))
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

func TestAdmissionTerminatingNamespaceIsExempt(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	mustCreate(t, admissionSkill(ns, "used", "1.0.0"))
	mustCreate(t, admissionBinding(ns, "pin", "used", "1.0.0", "cat"))
	eventuallyDenied(t, "delete referenced Skill", "is referenced by SkillBinding pin", func(dryRun bool) error {
		return k8sClient.Delete(ctx, admissionSkill(ns, "used"), dryRunOpts(dryRun)...)
	})

	// envtest runs no namespace controller: the namespace stays Terminating
	// with its objects, as the namespace controller would see it.
	if err := k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}
	eventuallyAdmitted(t, "delete referenced Skill in a terminating namespace", func() error {
		return k8sClient.Delete(ctx, admissionSkill(ns, "used"))
	})
}

func TestAdmissionBindingVersion(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	fakeReports.Store(imgBroken, brokenReport())
	skill := admissionSkill(ns, "s", "1.0.0", "2.0.0")
	skill.Spec.Versions[1].Image = imgBroken
	mustCreate(t, skill)
	eventually(t, "2.0.0 Invalid", func() error {
		var s v1alpha1.Skill
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(skill), &s); err != nil {
			return err
		}
		for _, v := range s.Status.Versions {
			if v.Version == "2.0.0" && v.State == SkillVersionInvalid {
				return nil
			}
		}
		return fmt.Errorf("status = %+v", s.Status.Versions)
	})

	eventuallyDenied(t, "bind an undeclared version", "Skill s does not declare version 9.9.9", func(dryRun bool) error {
		return k8sClient.Create(ctx, admissionBinding(ns, "b", "s", "9.9.9", "cat"), createOpts(dryRun)...)
	})
	eventuallyDenied(t, "bind an Invalid version", "version 2.0.0 of Skill s failed validation", func(dryRun bool) error {
		return k8sClient.Create(ctx, admissionBinding(ns, "b", "s", "2.0.0", "cat"), createOpts(dryRun)...)
	})
	// A binding may reference a Skill that does not exist yet (apply order).
	mustCreate(t, admissionBinding(ns, "early", "later", "1.0.0", "cat"))

	b := admissionBinding(ns, "b", "s", "1.0.0", "cat")
	mustCreate(t, b)
	eventuallyDenied(t, "move to an Invalid version", "failed validation", func(dryRun bool) error {
		return mutate(ctx, &v1alpha1.SkillBinding{ObjectMeta: b.ObjectMeta}, dryRun, func(o *v1alpha1.SkillBinding) {
			o.Spec.SkillRef.Version = "2.0.0"
		})
	})
	// Fields other than the version are not checked against the Skill.
	if err := mutate(ctx, &v1alpha1.SkillBinding{ObjectMeta: b.ObjectMeta}, false, func(o *v1alpha1.SkillBinding) {
		o.Spec.CatalogRefs = append(o.Spec.CatalogRefs, v1alpha1.CatalogReference{Name: "other"})
	}); err != nil {
		t.Fatalf("add catalogRef: %v", err)
	}
}

func TestAdmissionBindingVersionConflict(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	mustCreate(t, admissionSkill(ns, "s", "1.0.0", "1.1.0"))
	mustCreate(t, admissionBinding(ns, "first", "s", "1.0.0", "a"))

	// Either sibling on catalog a may be reported.
	want := "already binds Skill s version 1.0.0"
	eventuallyDenied(t, "conflicting binding", want, func(dryRun bool) error {
		return k8sClient.Create(ctx, admissionBinding(ns, "second", "s", "1.1.0", "b", "a"), createOpts(dryRun)...)
	})
	// Same version on a common catalog, or another version elsewhere, is fine.
	mustCreate(t, admissionBinding(ns, "same", "s", "1.0.0", "a"))
	second := admissionBinding(ns, "second", "s", "1.1.0", "b")
	mustCreate(t, second)
	eventuallyDenied(t, "add a conflicting catalogRef", want, func(dryRun bool) error {
		return mutate(ctx, &v1alpha1.SkillBinding{ObjectMeta: second.ObjectMeta}, dryRun, func(o *v1alpha1.SkillBinding) {
			o.Spec.CatalogRefs = append(o.Spec.CatalogRefs, v1alpha1.CatalogReference{Name: "a"})
		})
	})

	// Upgrading the only binding of a catalog is an in-place version change.
	if err := mutate(ctx, &v1alpha1.SkillBinding{ObjectMeta: second.ObjectMeta}, false, func(o *v1alpha1.SkillBinding) {
		o.Spec.SkillRef.Version = "1.0.0"
	}); err != nil {
		t.Fatalf("change version of a non-conflicting binding: %v", err)
	}
}

func TestAdmissionCatalogCapacity(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	cat := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "small", Namespace: ns},
		Spec:       v1alpha1.SkillCatalogSpec{MaxSkills: ptr.To(int32(2))},
	}
	mustCreate(t, cat)
	for _, name := range []string{"one", "two", "three"} {
		mustCreate(t, admissionSkill(ns, name, "1.0.0"))
	}
	mustCreate(t, admissionBinding(ns, "one", "one", "1.0.0", "small"))
	mustCreate(t, admissionBinding(ns, "two", "two", "1.0.0", "small"))
	eventually(t, "two skills mounted", func() error {
		var c v1alpha1.SkillCatalog
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "small"}, &c); err != nil {
			return err
		}
		if c.Status.BoundSkillCount != 2 {
			return fmt.Errorf("boundSkillCount = %d", c.Status.BoundSkillCount)
		}
		return nil
	})

	eventuallyDenied(t, "bind beyond maxSkills", "SkillCatalog small already mounts 2 skills (maxSkills 2)",
		func(dryRun bool) error {
			return k8sClient.Create(ctx, admissionBinding(ns, "three", "three", "1.0.0", "small"), createOpts(dryRun)...)
		})
	// Another binding of an already mounted Skill takes no new slot.
	mustCreate(t, admissionBinding(ns, "one-again", "one", "1.0.0", "small"))

	eventuallyDenied(t, "lower maxSkills below mounted skills", "maxSkills cannot be lowered", func(dryRun bool) error {
		return mutate(ctx, &v1alpha1.SkillCatalog{ObjectMeta: cat.ObjectMeta}, dryRun, func(c *v1alpha1.SkillCatalog) {
			c.Spec.MaxSkills = ptr.To(int32(1))
		})
	})
	if err := mutate(ctx, &v1alpha1.SkillCatalog{ObjectMeta: cat.ObjectMeta}, false, func(c *v1alpha1.SkillCatalog) {
		c.Spec.MaxSkills = ptr.To(int32(3))
	}); err != nil {
		t.Fatalf("raise maxSkills: %v", err)
	}
	eventuallyAdmitted(t, "bind once capacity is raised", func() error {
		return k8sClient.Create(ctx, admissionBinding(ns, "three", "three", "1.0.0", "small"))
	})

	// Deleting a targeted catalog stays allowed (like a RoleBinding's subject).
	if err := k8sClient.Delete(ctx, cat); err != nil {
		t.Fatalf("delete targeted catalog: %v", err)
	}
}

func TestAdmissionPullSecretInUse(t *testing.T) {
	ctx := context.Background()
	ns := newAdmissionNamespace(t)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "regcred",
			Namespace: ns,
			Labels:    map[string]string{SkillPullSecretLabel: SkillPullSecretLabelValue},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"ghcr.io":{"auth":"eDp5"}}}`)},
	}
	mustCreate(t, secret)
	skill := admissionSkill(ns, "private", "1.0.0")
	skill.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "regcred"}}
	mustCreate(t, skill)

	want := "Secret regcred is a pull Secret of Skill private"
	eventuallyDenied(t, "delete a referenced pull Secret", want, func(dryRun bool) error {
		return k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: secret.ObjectMeta}, dryRunOpts(dryRun)...)
	})
	eventuallyDenied(t, "remove the opt-in label", want, func(dryRun bool) error {
		return mutate(ctx, &corev1.Secret{ObjectMeta: secret.ObjectMeta}, dryRun, func(s *corev1.Secret) {
			delete(s.Labels, SkillPullSecretLabel)
		})
	})
	// Rotation in place is allowed.
	if err := mutate(ctx, &corev1.Secret{ObjectMeta: secret.ObjectMeta}, false, func(s *corev1.Secret) {
		s.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"ghcr.io":{"auth":"eDp6"}}}`)
	}); err != nil {
		t.Fatalf("rotate pull Secret: %v", err)
	}

	if err := mutate(ctx, &v1alpha1.Skill{ObjectMeta: skill.ObjectMeta}, false, func(s *v1alpha1.Skill) {
		s.Spec.ImagePullSecrets = nil
	}); err != nil {
		t.Fatalf("drop imagePullSecrets: %v", err)
	}
	eventuallyAdmitted(t, "delete an unreferenced pull Secret", func() error {
		err := k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: secret.ObjectMeta})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

func brokenReport() validation.Report {
	return validation.Report{QuarantinedCount: 1, Quarantined: []validation.Quarantined{{
		MountName: "broken", Reason: "invalid_skill", Detail: "SKILL.md: missing frontmatter",
	}}}
}
