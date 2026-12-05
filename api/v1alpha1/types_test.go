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

package v1alpha1

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestAddToScheme(t *testing.T) {
	t.Parallel()

	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}

	objs := []runtime.Object{
		&Skill{},
		&SkillList{},
		&SkillCatalog{},
		&SkillCatalogList{},
		&SkillBinding{},
		&SkillBindingList{},
	}
	for _, obj := range objs {
		gvks, _, err := s.ObjectKinds(obj)
		if err != nil {
			t.Fatalf("ObjectKinds(%T) error = %v", obj, err)
		}
		if len(gvks) != 1 || gvks[0].GroupVersion() != GroupVersion {
			t.Fatalf("ObjectKinds(%T) = %v, want groupVersion %v", obj, gvks, GroupVersion)
		}
	}
}

func TestDeepCopyIndependence(t *testing.T) {
	t.Parallel()

	skill := &Skill{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review", Namespace: "platform-skills"},
		Spec: SkillSpec{
			Versions: []SkillVersion{
				{
					Version: "1.0.0",
					Image:   "ghcr.io/acme/skills/sql-review@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				},
			},
		},
	}
	skillCopy := skill.DeepCopy()
	skillCopy.Spec.Versions[0].Version = "2.0.0"
	if skill.Spec.Versions[0].Version != "1.0.0" {
		t.Fatalf("Skill.DeepCopy() aliased Versions slice: got %q", skill.Spec.Versions[0].Version)
	}

	replicas := int32(2)
	maxSkills := int32(25)
	catalog := &SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "data-engineering", Namespace: "platform-skills"},
		Spec: SkillCatalogSpec{
			Replicas:         &replicas,
			MaxSkills:        &maxSkills,
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "ghcr-creds"}},
			Server: &ServerConfig{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
				},
			},
		},
		Status: SkillCatalogStatus{
			Endpoint:        "http://data-engineering.platform-skills.svc.cluster.local:8080/mcp",
			ReadyReplicas:   2,
			BoundSkillCount: 1,
			BoundSkills: []BoundSkillStatus{
				{
					Name:           "sql-review",
					Version:        "1.0.0",
					SourceBinding:  "sql-review-exposure",
					ImageReference: "ghcr.io/acme/skills/sql-review@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
					MountPath:      "/skills/sql-review",
				},
			},
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"},
			},
		},
	}
	catalogCopy := catalog.DeepCopy()
	*catalogCopy.Spec.Replicas = 5
	catalogCopy.Status.BoundSkills[0].Version = "1.1.0"
	if *catalog.Spec.Replicas != 2 || catalog.Status.BoundSkills[0].Version != "1.0.0" {
		t.Fatalf("SkillCatalog.DeepCopy() aliased fields: replicas=%d version=%q", *catalog.Spec.Replicas, catalog.Status.BoundSkills[0].Version)
	}

	binding := &SkillBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "sql-review-exposure", Namespace: "platform-skills"},
		Spec: SkillBindingSpec{
			SkillRef:    SkillReference{Name: "sql-review", Version: "1.0.0"},
			CatalogRefs: []CatalogReference{{Name: "data-engineering"}},
		},
		Status: SkillBindingStatus{
			BoundTargets: "1/1",
			CatalogStatuses: []CatalogBindingStatus{
				{Name: "data-engineering", State: "Bound", Reason: "Mounted"},
			},
		},
	}
	bindingCopy := binding.DeepCopy()
	bindingCopy.Spec.CatalogRefs[0].Name = "analytics"
	bindingCopy.Status.CatalogStatuses[0].State = "Pending"
	if binding.Spec.CatalogRefs[0].Name != "data-engineering" || binding.Status.CatalogStatuses[0].State != "Bound" {
		t.Fatalf("SkillBinding.DeepCopy() aliased slices")
	}
}
