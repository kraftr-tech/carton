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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const testDigest = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func makePullSecret(name string, labeled bool, secretType corev1.SecretType, dockerConfig string) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "platform-skills"},
		Type:       secretType,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(dockerConfig)},
	}
	if labeled {
		s.Labels = map[string]string{SkillPullSecretLabel: SkillPullSecretLabelValue}
	}
	return s
}

func skillWithSecrets(name string, secrets ...string) *v1alpha1.Skill {
	s := makeSkill(name, v1alpha1.SkillVersion{Version: "1.0.0", Image: "ghcr.io/acme/skills/" + name + testDigest})
	for _, sec := range secrets {
		s.Spec.ImagePullSecrets = append(s.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: sec})
	}
	return s
}

func TestRegistryOf(t *testing.T) {
	tests := []struct {
		ref, host, path string
	}{
		{"busybox" + testDigest, "docker.io", "library/busybox"},
		{"acme/skill" + testDigest, "docker.io", "acme/skill"},
		{"docker.io/acme/skill:1.0" + testDigest, "docker.io", "acme/skill"},
		{"index.docker.io/acme/skill" + testDigest, "docker.io", "acme/skill"},
		{"ghcr.io/acme/skills/sql" + testDigest, "ghcr.io", "acme/skills/sql"},
		{"localhost:5001/skills/hello:1.0.0" + testDigest, "localhost:5001", "skills/hello"},
		{"localhost/skills/hello", "localhost", "skills/hello"},
		{"Registry.Example.com:443/a/b", "registry.example.com:443", "a/b"},
	}
	for _, tt := range tests {
		host, path := registryOf(tt.ref)
		if host != tt.host || path != tt.path {
			t.Errorf("registryOf(%q) = (%q, %q), want (%q, %q)", tt.ref, host, path, tt.host, tt.path)
		}
	}
}

func TestRegistryKeyMatches(t *testing.T) {
	tests := []struct {
		key, host, path string
		want            bool
	}{
		{"ghcr.io", "ghcr.io", "acme/skills/sql", true},
		{"https://ghcr.io", "ghcr.io", "acme/skills/sql", true},
		{"GHCR.io", "ghcr.io", "acme/x", true},
		{"ghcr.io", "quay.io", "acme/x", false},
		{"ghcr.io/acme", "ghcr.io", "acme/skills/sql", true},
		{"ghcr.io/acme/", "ghcr.io", "acme", true},
		{"ghcr.io/acme", "ghcr.io", "acmecorp/sql", false},
		{"ghcr.io/other", "ghcr.io", "acme/sql", false},
		{"*.example.com", "registry.example.com", "a", true},
		{"*.example.com", "example.com", "a", false},
		{"*.example.com", "a.b.example.com", "a", false},
		{"localhost:5001", "localhost:5001", "skills/hello", true},
		{"localhost:5001", "localhost", "skills/hello", false},
		{"localhost", "localhost:5001", "skills/hello", false},
		{"https://index.docker.io/v1/", "docker.io", "acme/skill", true},
		{"docker.io", "docker.io", "library/busybox", true},
		{"[", "ghcr.io", "a", false},
	}
	for _, tt := range tests {
		if got := registryKeyMatches(tt.key, tt.host, tt.path); got != tt.want {
			t.Errorf("registryKeyMatches(%q, %q, %q) = %v, want %v", tt.key, tt.host, tt.path, got, tt.want)
		}
	}
}

func TestCheckSkillPullCredentials(t *testing.T) {
	ghcr := `{"auths":{"ghcr.io":{"auth":"dXNlcjpwYXNz"}}}`
	quay := `{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`
	secrets := map[string]*corev1.Secret{
		"ghcr":      makePullSecret("ghcr", true, corev1.SecretTypeDockerConfigJson, ghcr),
		"quay":      makePullSecret("quay", true, corev1.SecretTypeDockerConfigJson, quay),
		"unlabeled": makePullSecret("unlabeled", false, corev1.SecretTypeDockerConfigJson, ghcr),
		"opaque":    makePullSecret("opaque", true, corev1.SecretTypeOpaque, ghcr),
		"garbage":   makePullSecret("garbage", true, corev1.SecretTypeDockerConfigJson, "{not json"),
	}

	tests := []struct {
		name    string
		skill   *v1alpha1.Skill
		wantErr []string
	}{
		{name: "no secrets declared is not checked", skill: skillWithSecrets("a")},
		{name: "matching secret", skill: skillWithSecrets("a", "ghcr")},
		{name: "any matching secret wins over broken ones", skill: skillWithSecrets("a", "missing", "quay", "ghcr")},
		{name: "wrong registry", skill: skillWithSecrets("a", "quay"),
			wantErr: []string{"no imagePullSecret of Skill a has credentials for registry ghcr.io"}},
		{name: "missing secret", skill: skillWithSecrets("a", "missing"),
			wantErr: []string{"Secret missing not found or not labeled " + SkillPullSecretLabel}},
		{name: "unlabeled secret", skill: skillWithSecrets("a", "unlabeled"),
			wantErr: []string{"Secret unlabeled is not labeled"}},
		{name: "wrong type", skill: skillWithSecrets("a", "opaque"),
			wantErr: []string{"Secret opaque has type Opaque"}},
		{name: "invalid docker config", skill: skillWithSecrets("a", "garbage"),
			wantErr: []string{"Secret garbage: invalid .dockerconfigjson"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckSkillPullCredentials(tt.skill, tt.skill.Spec.Versions[0].Image, secrets)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}

	if err := CheckSkillPullCredentials(nil, "ghcr.io/a"+testDigest, nil); err != nil {
		t.Errorf("nil skill: unexpected error %v", err)
	}
}

func TestResolveForCatalog_CredentialIssuesDoNotClaimSkillOrCapacity(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	catalog := &v1alpha1.SkillCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "cat"},
		Spec: v1alpha1.SkillCatalogSpec{
			MaxSkills:        int32Ptr(1),
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "catalog-creds"}},
		},
	}
	secrets := map[string]*corev1.Secret{
		"ghcr": makePullSecret("ghcr", true, corev1.SecretTypeDockerConfigJson, `{"auths":{"ghcr.io":{}}}`),
	}
	skills := map[string]*v1alpha1.Skill{
		"broken": skillWithSecrets("broken", "missing"),
		"good":   skillWithSecrets("good", "ghcr", "catalog-creds"),
	}
	// The earlier, broken binding must not consume the single maxSkills slot.
	bindings := []v1alpha1.SkillBinding{
		makeBinding("b-broken", "broken", "1.0.0", t0, "cat"),
		makeBinding("b-good", "good", "1.0.0", t0.Add(time.Minute), "cat"),
	}

	res := ResolveForCatalog(catalog, bindings, skills, secrets)

	if len(res.Accepted) != 1 || res.Accepted[0].SkillName != "good" {
		t.Fatalf("accepted = %+v, want only good", res.Accepted)
	}
	if len(res.Overflowed) != 0 {
		t.Fatalf("overflowed = %+v, want none", res.Overflowed)
	}
	if len(res.CredentialIssues) != 1 ||
		res.CredentialIssues[0].BindingName != "b-broken" ||
		res.CredentialIssues[0].SkillName != "broken" ||
		res.CredentialIssues[0].Version != "1.0.0" {
		t.Fatalf("credentialIssues = %+v", res.CredentialIssues)
	}

	got := PodPullSecrets(catalog, res.Accepted)
	want := []string{"catalog-creds", "ghcr"}
	if len(got) != len(want) {
		t.Fatalf("PodPullSecrets = %+v, want %v", got, want)
	}
	for i := range want {
		if got[i].Name != want[i] {
			t.Fatalf("PodPullSecrets = %+v, want %v", got, want)
		}
	}
}

func TestPodPullSecrets_SortedAndDeduplicated(t *testing.T) {
	catalog := &v1alpha1.SkillCatalog{Spec: v1alpha1.SkillCatalogSpec{
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "z-catalog"}, {Name: "z-catalog"}},
	}}
	accepted := []ResolvedSkill{
		{SkillName: "a", PullSecrets: []string{"quay", "ghcr"}},
		{SkillName: "b", PullSecrets: []string{"ghcr", "z-catalog"}},
		{SkillName: "c"},
	}
	got := PodPullSecrets(catalog, accepted)
	want := []string{"z-catalog", "ghcr", "quay"}
	if len(got) != len(want) {
		t.Fatalf("PodPullSecrets = %+v, want %v", got, want)
	}
	for i := range want {
		if got[i].Name != want[i] {
			t.Fatalf("PodPullSecrets = %+v, want %v", got, want)
		}
	}

	if got := PodPullSecrets(&v1alpha1.SkillCatalog{}, nil); got != nil {
		t.Fatalf("PodPullSecrets(empty) = %+v, want nil", got)
	}
}

func int32Ptr(v int32) *int32 { return &v }
