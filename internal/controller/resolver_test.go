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
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	testDigestA = "ghcr.io/acme/skills/sample@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDigestB = "ghcr.io/acme/skills/sample@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// makeSkill returns a Skill whose versions are all Validated with
// frontmatter.name equal to the Skill name.
func makeSkill(name string, versions ...v1alpha1.SkillVersion) *v1alpha1.Skill {
	s := makeUnvalidatedSkill(name, versions...)
	for _, v := range versions {
		s.Status.Versions = append(s.Status.Versions, v1alpha1.SkillVersionStatus{
			Version: v.Version, Image: v.Image, State: SkillVersionValidated, SkillName: name,
		})
	}
	return s
}

func makeUnvalidatedSkill(name string, versions ...v1alpha1.SkillVersion) *v1alpha1.Skill {
	return &v1alpha1.Skill{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "platform-skills"},
		Spec:       v1alpha1.SkillSpec{Versions: versions},
	}
}

func makeBinding(name, skillName, version string, created time.Time, catalogs ...string) v1alpha1.SkillBinding {
	refs := make([]v1alpha1.CatalogReference, 0, len(catalogs))
	for _, c := range catalogs {
		refs = append(refs, v1alpha1.CatalogReference{Name: c})
	}
	return v1alpha1.SkillBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "platform-skills",
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: v1alpha1.SkillBindingSpec{
			SkillRef:    v1alpha1.SkillReference{Name: skillName, Version: version},
			CatalogRefs: refs,
		},
	}
}

func TestResolveForCatalog_NilCatalog(t *testing.T) {
	res := ResolveForCatalog(nil, nil, nil, nil)
	if len(res.Accepted) != 0 || len(res.Conflicts) != 0 || len(res.Overflowed) != 0 {
		t.Fatalf("expected empty result for nil catalog, got %+v", res)
	}
}

func TestResolveForCatalog_IdempotentUnionAndFiltering(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "data-engineering"},
	}
	skills := map[string]*v1alpha1.Skill{
		"sql-review": makeSkill("sql-review", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
		"other":      makeSkill("other", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestB}),
	}
	// Pass duplicate bindings out of chronological order plus an unrelated binding.
	bindings := []v1alpha1.SkillBinding{
		makeBinding("b-later", "sql-review", "1.0.0", t0.Add(time.Minute), "data-engineering"),
		makeBinding("b-other-catalog", "other", "1.0.0", t0, "analytics"),
		makeBinding("b-earliest", "sql-review", "1.0.0", t0, "data-engineering", "analytics"),
	}

	res := ResolveForCatalog(catalog, bindings, skills, nil)
	if len(res.Accepted) != 1 {
		t.Fatalf("expected 1 accepted skill, got %d: %+v", len(res.Accepted), res.Accepted)
	}
	got := res.Accepted[0]
	if got.SkillName != "sql-review" || got.Version != "1.0.0" || got.SourceBinding != "b-earliest" ||
		got.ImageReference != testDigestA || got.MountPath != "/skills/sql-review" {
		t.Fatalf("unexpected resolved skill: %+v", got)
	}
	if len(res.Conflicts) != 0 || len(res.Overflowed) != 0 || len(res.MissingSkills) != 0 || len(res.MissingVersions) != 0 {
		t.Fatalf("expected no diagnostics, got %+v", res)
	}
}

func TestResolveForCatalog_VersionConflictDeterministicOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "data-engineering"},
	}
	skills := map[string]*v1alpha1.Skill{
		"sql-review": makeSkill("sql-review",
			v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA},
			v1alpha1.SkillVersion{Version: "1.1.0", Image: testDigestB},
		),
	}

	b1 := makeBinding("b-alpha", "sql-review", "1.0.0", t0, "data-engineering")
	b2 := makeBinding("b-beta", "sql-review", "1.1.0", t0, "data-engineering") // same timestamp, later name
	b3 := makeBinding("b-newer", "sql-review", "1.1.0", t0.Add(time.Second), "data-engineering")

	// Test both forward and reversed input orders to verify input-order independence.
	for name, input := range map[string][]v1alpha1.SkillBinding{
		"forward": {b1, b2, b3},
		"reverse": {b3, b2, b1},
	} {
		t.Run(name, func(t *testing.T) {
			res := ResolveForCatalog(catalog, input, skills, nil)
			if len(res.Accepted) != 1 {
				t.Fatalf("expected 1 accepted skill, got %+v", res.Accepted)
			}
			if res.Accepted[0].Version != "1.0.0" || res.Accepted[0].SourceBinding != "b-alpha" {
				t.Fatalf("expected b-alpha@1.0.0 to win, got %+v", res.Accepted[0])
			}
			if len(res.Conflicts) != 2 {
				t.Fatalf("expected 2 conflicts, got %+v", res.Conflicts)
			}
			if res.Conflicts[0].BindingName != "b-beta" ||
				res.Conflicts[0].RequestedVersion != "1.1.0" ||
				res.Conflicts[0].WinningVersion != "1.0.0" ||
				res.Conflicts[0].WinningBinding != "b-alpha" {
				t.Fatalf("unexpected first conflict: %+v", res.Conflicts[0])
			}
			if res.Conflicts[1].BindingName != "b-newer" {
				t.Fatalf("unexpected second conflict: %+v", res.Conflicts[1])
			}
		})
	}
}

func TestResolveForCatalog_MaxSkillsDefaultAndTieBreak(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	t.Run("nil MaxSkills defaults to 25", func(t *testing.T) {
		catalog := &v1alpha1.SkillCatalog{
			ObjectMeta: metav1.ObjectMeta{Name: "default-cap"},
		}
		skills := make(map[string]*v1alpha1.Skill, 27)
		bindings := make([]v1alpha1.SkillBinding, 0, 27)
		for i := range 27 {
			sName := fmt.Sprintf("skill-%02d", i)
			skills[sName] = makeSkill(sName, v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA})
			bindings = append(bindings, makeBinding(fmt.Sprintf("bind-%02d", i), sName, "1.0.0", t0, "default-cap"))
		}

		res := ResolveForCatalog(catalog, bindings, skills, nil)
		if len(res.Accepted) != DefaultMaxSkills {
			t.Fatalf("expected %d accepted skills, got %d", DefaultMaxSkills, len(res.Accepted))
		}
		if len(res.Overflowed) != 2 {
			t.Fatalf("expected 2 overflowed bindings, got %+v", res.Overflowed)
		}
		if res.Overflowed[0].BindingName != "bind-25" || res.Overflowed[1].BindingName != "bind-26" {
			t.Fatalf("unexpected overflowed bindings: %+v", res.Overflowed)
		}
	})

	t.Run("explicit MaxSkills same-second tie-breaking and lexicographical output", func(t *testing.T) {
		catalog := &v1alpha1.SkillCatalog{
			ObjectMeta: metav1.ObjectMeta{Name: "small-cap"},
			Spec:       v1alpha1.SkillCatalogSpec{MaxSkills: ptr.To(int32(2))},
		}
		skills := map[string]*v1alpha1.Skill{
			"zeta":  makeSkill("zeta", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
			"alpha": makeSkill("alpha", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
			"mid":   makeSkill("mid", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
		}
		bindings := []v1alpha1.SkillBinding{
			makeBinding("b-3", "mid", "1.0.0", t0, "small-cap"),
			makeBinding("b-1", "zeta", "1.0.0", t0, "small-cap"),
			makeBinding("b-2", "alpha", "1.0.0", t0, "small-cap"),
		}

		res := ResolveForCatalog(catalog, bindings, skills, nil)
		if len(res.Accepted) != 2 {
			t.Fatalf("expected 2 accepted skills, got %+v", res.Accepted)
		}
		// Accepted must be sorted lexicographically by SkillName (alpha before zeta),
		// even though b-1 (zeta) was selected before b-2 (alpha).
		if res.Accepted[0].SkillName != "alpha" || res.Accepted[1].SkillName != "zeta" {
			t.Fatalf("expected lexicographical accepted order [alpha, zeta], got %+v", res.Accepted)
		}
		if len(res.Overflowed) != 1 || res.Overflowed[0].BindingName != "b-3" || res.Overflowed[0].SkillName != "mid" {
			t.Fatalf("expected b-3 (mid) to overflow, got %+v", res.Overflowed)
		}
	})
}

func TestResolveForCatalog_MissingSkillAndVersion(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "data-engineering"},
	}
	skills := map[string]*v1alpha1.Skill{
		"present": makeSkill("present", v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}),
	}
	bindings := []v1alpha1.SkillBinding{
		makeBinding("b-missing-skill-1", "ghost", "1.0.0", t0, "data-engineering"),
		makeBinding("b-missing-skill-2", "ghost", "2.0.0", t0.Add(time.Second), "data-engineering"),
		makeBinding("b-missing-ver-1", "present", "2.0.0", t0.Add(2*time.Second), "data-engineering"),
		makeBinding("b-missing-ver-2", "present", "2.0.0", t0.Add(3*time.Second), "data-engineering"),
		makeBinding("b-ok", "present", "1.0.0", t0.Add(4*time.Second), "data-engineering"),
	}

	res := ResolveForCatalog(catalog, bindings, skills, nil)
	if len(res.Accepted) != 1 || res.Accepted[0].SkillName != "present" {
		t.Fatalf("expected present@1.0.0 accepted, got %+v", res.Accepted)
	}
	if len(res.MissingSkills) != 1 || res.MissingSkills[0] != "ghost" {
		t.Fatalf("expected deduplicated missing skill [ghost], got %+v", res.MissingSkills)
	}
	if len(res.MissingVersions) != 1 || res.MissingVersions[0] != "present@2.0.0" {
		t.Fatalf("expected deduplicated missing version [present@2.0.0], got %+v", res.MissingVersions)
	}
}

func TestVolumeNameForSkill(t *testing.T) {
	dns1123Label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	longName := strings.Repeat("a", 253)

	names := []string{"sql-review", "a", "my.dotted.skill-name", longName}
	seen := make(map[string]string, len(names))
	for _, crName := range names {
		vol := VolumeNameForSkill(crName)
		if len(vol) != 18 {
			t.Errorf("VolumeNameForSkill(%q) = %q (len %d), want len 18", crName, vol, len(vol))
		}
		if !strings.HasPrefix(vol, "skill-") {
			t.Errorf("VolumeNameForSkill(%q) = %q, want prefix skill-", crName, vol)
		}
		if !dns1123Label.MatchString(vol) {
			t.Errorf("VolumeNameForSkill(%q) = %q is not a valid DNS-1123 label", crName, vol)
		}
		if prev, dup := seen[vol]; dup {
			t.Errorf("collision between %q and %q: %q", prev, crName, vol)
		}
		seen[vol] = crName
		// Verify determinism.
		if got2 := VolumeNameForSkill(crName); got2 != vol {
			t.Errorf("VolumeNameForSkill(%q) not deterministic: %q != %q", crName, vol, got2)
		}
	}
}
