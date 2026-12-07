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
	"encoding/json"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

func served(skill, version, binding, image string) ResolvedSkill {
	return ResolvedSkill{
		SkillName: skill, Version: version, SourceBinding: binding,
		ImageReference: image, MountPath: skillsMountPrefix + skill, FrontmatterName: skill,
	}
}

func findAccepted(t *testing.T, res ResolutionResult, skill string) ResolvedSkill {
	t.Helper()
	for _, s := range res.Accepted {
		if s.SkillName == skill {
			return s
		}
	}
	t.Fatalf("%s not accepted: %+v", skill, res.Accepted)
	return ResolvedSkill{}
}

func TestResolveForCatalogServing_Retention(t *testing.T) {
	catalog := &v1alpha1.SkillCatalog{}
	catalog.Name = "cat"
	t0 := time.Now()
	v1 := v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}
	v2 := v1alpha1.SkillVersion{Version: "2.0.0", Image: testDigestB}
	current := []ResolvedSkill{served("sql", "1.0.0", "pin", testDigestA)}

	tests := []struct {
		name         string
		skills       map[string]*v1alpha1.Skill
		bindings     []v1alpha1.SkillBinding
		wantRetained bool
		wantVersion  string
		wantReason   string
	}{
		{
			name:        "upgrade validated: new version served",
			skills:      map[string]*v1alpha1.Skill{"sql": makeSkill("sql", v1, v2)},
			bindings:    []v1alpha1.SkillBinding{makeBinding("pin", "sql", "2.0.0", t0, "cat")},
			wantVersion: "2.0.0",
		},
		{
			name: "upgrade pending validation (V2)",
			skills: map[string]*v1alpha1.Skill{"sql": func() *v1alpha1.Skill {
				s := makeSkill("sql", v1)
				s.Spec.Versions = append(s.Spec.Versions, v2)
				return s
			}()},
			bindings:     []v1alpha1.SkillBinding{makeBinding("pin", "sql", "2.0.0", t0, "cat")},
			wantRetained: true, wantVersion: "1.0.0", wantReason: StateAwaitingValidation,
		},
		{
			name: "moved to a version that became Invalid",
			skills: map[string]*v1alpha1.Skill{"sql": func() *v1alpha1.Skill {
				s := makeSkill("sql", v1, v2)
				s.Status.Versions[1].State = SkillVersionInvalid
				return s
			}()},
			bindings:     []v1alpha1.SkillBinding{makeBinding("pin", "sql", "2.0.0", t0, "cat")},
			wantRetained: true, wantVersion: "1.0.0", wantReason: StateInvalidSkill,
		},
		{
			name:         "served version pruned by a race (S5)",
			skills:       map[string]*v1alpha1.Skill{"sql": makeSkill("sql", v2)},
			bindings:     []v1alpha1.SkillBinding{makeBinding("pin", "sql", "1.0.0", t0, "cat")},
			wantRetained: true, wantVersion: "1.0.0", wantReason: StateVersionNotFound,
		},
		{
			name:         "Skill deleted by a race (S2)",
			skills:       map[string]*v1alpha1.Skill{},
			bindings:     []v1alpha1.SkillBinding{makeBinding("pin", "sql", "1.0.0", t0, "cat")},
			wantRetained: true, wantVersion: "1.0.0", wantReason: StateSkillNotFound,
		},
		{
			name: "credentials broken after the fact (S7)",
			skills: map[string]*v1alpha1.Skill{"sql": func() *v1alpha1.Skill {
				s := makeSkill("sql", v1)
				s.Spec.ImagePullSecrets = append(s.Spec.ImagePullSecrets, skillWithSecrets("x", "gone").Spec.ImagePullSecrets...)
				return s
			}()},
			bindings:     []v1alpha1.SkillBinding{makeBinding("pin", "sql", "1.0.0", t0, "cat")},
			wantRetained: true, wantVersion: "1.0.0", wantReason: StateMissingPullCredentials,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := ResolveForCatalogServing(catalog, tt.bindings, tt.skills, nil, current)
			got := findAccepted(t, res, "sql")
			if got.Retained != tt.wantRetained || got.Version != tt.wantVersion || got.RetainedReason != tt.wantReason {
				t.Fatalf("got %+v, want retained=%v version=%s reason=%s", got, tt.wantRetained, tt.wantVersion, tt.wantReason)
			}
			if got.SourceBinding != "pin" || got.MountPath != "/skills/sql" {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestResolveForCatalogServing_ExplicitIntentStopsServing(t *testing.T) {
	catalog := &v1alpha1.SkillCatalog{}
	catalog.Name = "cat"
	t0 := time.Now()
	v1 := v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA}
	current := []ResolvedSkill{served("sql", "1.0.0", "pin", testDigestA)}

	// Binding deleted, or catalogRef removed.
	for name, bindings := range map[string][]v1alpha1.SkillBinding{
		"binding deleted":    nil,
		"catalogRef removed": {makeBinding("pin", "sql", "1.0.0", t0, "other")},
		"other binding":      {makeBinding("someone-else", "sql", "9.9.9", t0, "cat")},
	} {
		t.Run(name, func(t *testing.T) {
			res := ResolveForCatalogServing(catalog, bindings, map[string]*v1alpha1.Skill{}, nil, current)
			if len(res.Accepted) != 0 {
				t.Fatalf("accepted = %+v", res.Accepted)
			}
		})
	}

	// The served version itself was revalidated Invalid (V4): not retained.
	t.Run("served version now Invalid", func(t *testing.T) {
		s := makeSkill("sql", v1)
		s.Status.Versions[0].State = SkillVersionInvalid
		res := ResolveForCatalogServing(catalog, []v1alpha1.SkillBinding{makeBinding("pin", "sql", "1.0.0", t0, "cat")},
			map[string]*v1alpha1.Skill{"sql": s}, nil, current)
		if len(res.Accepted) != 0 || len(res.Invalid) != 1 {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestResolveForCatalogServing_IncumbentsClaimFirst(t *testing.T) {
	t0 := time.Now()
	digestC := "ghcr.io/acme/skills/sample@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	// B8: an older binding is edited to a version declaring the name served
	// by a later binding's Skill. The served skill keeps its name and the
	// edited binding keeps its previous version.
	t.Run("name collision on edit (B8)", func(t *testing.T) {
		catalog := &v1alpha1.SkillCatalog{}
		catalog.Name = "cat"
		older := makeSkill("older",
			v1alpha1.SkillVersion{Version: "1.0.0", Image: testDigestA},
			v1alpha1.SkillVersion{Version: "2.0.0", Image: testDigestB})
		older.Status.Versions[1].SkillName = "newer"
		newer := makeSkill("newer", v1alpha1.SkillVersion{Version: "1.0.0", Image: digestC})
		bindings := []v1alpha1.SkillBinding{
			makeBinding("a-older", "older", "2.0.0", t0, "cat"),
			makeBinding("b-newer", "newer", "1.0.0", t0.Add(time.Second), "cat"),
		}
		current := []ResolvedSkill{
			served("older", "1.0.0", "a-older", testDigestA),
			served("newer", "1.0.0", "b-newer", digestC),
		}
		res := ResolveForCatalogServing(catalog, bindings, map[string]*v1alpha1.Skill{"older": older, "newer": newer}, nil, current)
		if got := findAccepted(t, res, "newer"); got.Retained || got.Version != "1.0.0" {
			t.Fatalf("newer = %+v", got)
		}
		got := findAccepted(t, res, "older")
		if !got.Retained || got.Version != "1.0.0" || got.RetainedReason != StateNameCollision {
			t.Fatalf("older = %+v", got)
		}
		if len(res.NameCollisions) != 1 || res.NameCollisions[0].WinningSkill != "newer" {
			t.Fatalf("collisions = %+v", res.NameCollisions)
		}

		// Without a served set, the older binding preempts the served skill.
		res = ResolveForCatalog(catalog, bindings, map[string]*v1alpha1.Skill{"older": older, "newer": newer}, nil)
		if got := findAccepted(t, res, "older"); got.Version != "2.0.0" {
			t.Fatalf("stateless older = %+v", got)
		}
	})

	// A retained skill keeps its maxSkills slot against a new binding.
	t.Run("capacity", func(t *testing.T) {
		catalog := &v1alpha1.SkillCatalog{Spec: v1alpha1.SkillCatalogSpec{MaxSkills: ptr.To(int32(1))}}
		catalog.Name = "cat"
		pending := makeUnvalidatedSkill("first", v1alpha1.SkillVersion{Version: "2.0.0", Image: testDigestB})
		second := makeSkill("second", v1alpha1.SkillVersion{Version: "1.0.0", Image: digestC})
		bindings := []v1alpha1.SkillBinding{
			makeBinding("first", "first", "2.0.0", t0, "cat"),
			makeBinding("second", "second", "1.0.0", t0.Add(time.Second), "cat"),
		}
		res := ResolveForCatalogServing(catalog, bindings, map[string]*v1alpha1.Skill{"first": pending, "second": second}, nil,
			[]ResolvedSkill{served("first", "1.0.0", "first", testDigestA)})
		if len(res.Accepted) != 1 || !res.Accepted[0].Retained || res.Accepted[0].SkillName != "first" {
			t.Fatalf("accepted = %+v", res.Accepted)
		}
		if len(res.Overflowed) != 1 || res.Overflowed[0].SkillName != "second" {
			t.Fatalf("overflowed = %+v", res.Overflowed)
		}
	})
}

func TestResolvedSkillAnnotationRoundTrip(t *testing.T) {
	in := []ResolvedSkill{served("sql", "1.0.0", "pin", testDigestA)}
	in[0].PullSecrets = []string{"regcred"}
	in[0].Retained, in[0].RetainedReason = true, StateAwaitingValidation
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out []ResolvedSkill
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	want := in[0]
	want.Retained, want.RetainedReason = false, ""
	if len(out) != 1 || out[0].SkillName != want.SkillName || out[0].ImageReference != want.ImageReference ||
		out[0].FrontmatterName != want.FrontmatterName || out[0].PullSecrets[0] != "regcred" || out[0].Retained {
		t.Fatalf("round trip = %+v (raw %s)", out, raw)
	}
}

func TestIdentityChanges(t *testing.T) {
	old := []ResolvedSkill{served("first", "1.0.0", "a", testDigestA), served("keep", "1.0.0", "k", testDigestA)}
	old[0].FrontmatterName = "shared"

	takeover := served("second", "1.0.0", "b", testDigestB)
	takeover.FrontmatterName = "shared"
	upgrade := served("keep", "2.0.0", "k", testDigestB)

	got := identityChanges(old, []ResolvedSkill{takeover, upgrade})
	if len(got) != 1 || got[0].name != "shared" || got[0].from.SkillName != "first" || got[0].to.SkillName != "second" {
		t.Fatalf("changes = %+v", got)
	}
	if got := identityChanges(nil, []ResolvedSkill{takeover}); len(got) != 0 {
		t.Fatalf("first projection reported changes: %+v", got)
	}
}
