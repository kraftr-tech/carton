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

// Package controller implements the Carton Kubernetes controllers and
// deterministic SkillBinding resolution logic.
package controller

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	// DefaultMaxSkills is the default maximum number of distinct skills mounted
	// into a SkillCatalog when spec.maxSkills is unset.
	DefaultMaxSkills = 25

	skillsMountPrefix = "/skills/"
)

// ResolvedSkill describes a single accepted (Skill, version) pair to be mounted
// into a SkillCatalog Deployment.
type ResolvedSkill struct {
	SkillName      string
	Version        string
	SourceBinding  string
	ImageReference string
	MountPath      string
	// FrontmatterName is the validated SKILL.md frontmatter.name.
	FrontmatterName string
	// PullSecrets are the Skill.spec.imagePullSecrets names to add to the pod.
	PullSecrets []string
}

// ValidationDetail records a SkillBinding skipped because its (Skill, version)
// is not Validated yet (Pending) or failed validation (Invalid).
type ValidationDetail struct {
	BindingName string
	SkillName   string
	Version     string
	Reason      string
	Message     string
}

// NameCollisionDetail records a SkillBinding skipped because its validated
// frontmatter.name is already served by another Skill in the catalog.
type NameCollisionDetail struct {
	BindingName     string
	SkillName       string
	Version         string
	FrontmatterName string
	WinningSkill    string
	WinningBinding  string
}

// ConflictDetail records a SkillBinding whose requested version conflicted with
// an earlier-ordered binding for the same Skill on the same SkillCatalog.
type ConflictDetail struct {
	BindingName      string
	SkillName        string
	RequestedVersion string
	WinningVersion   string
	WinningBinding   string
}

// OverflowDetail records a SkillBinding skipped because the SkillCatalog
// reached its maxSkills capacity.
type OverflowDetail struct {
	BindingName string
	SkillName   string
}

// CredentialIssue records a SkillBinding skipped because its Skill declares
// imagePullSecrets that do not cover the selected version's registry.
type CredentialIssue struct {
	BindingName string
	SkillName   string
	Version     string
	Message     string
}

// ResolutionResult holds the deterministic outcome of resolving all namespace
// SkillBindings targeting a single SkillCatalog.
type ResolutionResult struct {
	Accepted        []ResolvedSkill
	Conflicts       []ConflictDetail
	Overflowed      []OverflowDetail
	MissingSkills   []string
	MissingVersions []string
	// CredentialIssues lists bindings rejected by CheckSkillPullCredentials.
	// They are excluded before conflict and capacity checks, so they neither
	// claim the Skill nor consume a maxSkills slot.
	CredentialIssues []CredentialIssue
	// AwaitingValidation and Invalid list bindings whose version is not
	// Validated. Like credential issues, they claim nothing.
	AwaitingValidation []ValidationDetail
	Invalid            []ValidationDetail
	// NameCollisions lists bindings excluded because their frontmatter.name is
	// already claimed by an earlier-ordered binding of another Skill.
	NameCollisions []NameCollisionDetail
}

// VolumeNameForSkill returns a deterministic, collision-free DNS-1123 label
// volume name (18 characters, well below the 63-character Kubernetes limit)
// derived from the Skill CR metadata.name.
func VolumeNameForSkill(crName string) string {
	sum := sha256.Sum256([]byte(crName))
	return "skill-" + hex.EncodeToString(sum[:])[:12]
}

// ResolveForCatalog deterministically resolves all SkillBindings targeting
// catalog against skillsByName using only spec fields and the opted-in pull
// Secrets in secretsByName. Matching bindings are
// processed in (creationTimestamp, metadata.name) order and Accepted skills are
// returned sorted lexicographically by SkillName.
func ResolveForCatalog(
	catalog *v1alpha1.SkillCatalog,
	bindings []v1alpha1.SkillBinding,
	skillsByName map[string]*v1alpha1.Skill,
	secretsByName map[string]*corev1.Secret,
) ResolutionResult {
	var res ResolutionResult
	if catalog == nil {
		return res
	}

	maxSkills := DefaultMaxSkills
	if catalog.Spec.MaxSkills != nil {
		maxSkills = int(*catalog.Spec.MaxSkills)
	}

	matching := make([]v1alpha1.SkillBinding, 0, len(bindings))
	for _, b := range bindings {
		if bindingTargetsCatalog(&b, catalog.Name) {
			matching = append(matching, b)
		}
	}

	slices.SortFunc(matching, compareBindings)

	acceptedBySkill := make(map[string]ResolvedSkill)
	acceptedByFrontmatter := make(map[string]ResolvedSkill)
	seenMissingSkills := make(map[string]struct{})
	seenMissingVersions := make(map[string]struct{})

	for _, b := range matching {
		skillName := b.Spec.SkillRef.Name
		version := b.Spec.SkillRef.Version

		skill := skillsByName[skillName]
		if skill == nil {
			if _, ok := seenMissingSkills[skillName]; !ok {
				seenMissingSkills[skillName] = struct{}{}
				res.MissingSkills = append(res.MissingSkills, skillName)
			}
			continue
		}

		imageRef, found := findSkillVersion(skill, version)
		if !found {
			key := skillName + "@" + version
			if _, ok := seenMissingVersions[key]; !ok {
				seenMissingVersions[key] = struct{}{}
				res.MissingVersions = append(res.MissingVersions, key)
			}
			continue
		}

		if err := CheckSkillPullCredentials(skill, imageRef, secretsByName); err != nil {
			res.CredentialIssues = append(res.CredentialIssues, CredentialIssue{
				BindingName: b.Name,
				SkillName:   skillName,
				Version:     version,
				Message:     err.Error(),
			})
			continue
		}

		vs := ValidationFor(skill, version, imageRef)
		switch {
		case vs == nil || vs.State == SkillVersionPending:
			d := ValidationDetail{BindingName: b.Name, SkillName: skillName, Version: version}
			if vs != nil {
				d.Reason, d.Message = vs.Reason, vs.Message
			}
			res.AwaitingValidation = append(res.AwaitingValidation, d)
			continue
		case vs.State == SkillVersionInvalid:
			res.Invalid = append(res.Invalid, ValidationDetail{
				BindingName: b.Name, SkillName: skillName, Version: version,
				Reason: vs.Reason, Message: vs.Message,
			})
			continue
		}

		if existing, exists := acceptedBySkill[skillName]; exists {
			if existing.Version == version {
				// Idempotent union: keep earliest SourceBinding.
				continue
			}
			res.Conflicts = append(res.Conflicts, ConflictDetail{
				BindingName:      b.Name,
				SkillName:        skillName,
				RequestedVersion: version,
				WinningVersion:   existing.Version,
				WinningBinding:   existing.SourceBinding,
			})
			continue
		}

		if winner, taken := acceptedByFrontmatter[vs.SkillName]; taken {
			res.NameCollisions = append(res.NameCollisions, NameCollisionDetail{
				BindingName:     b.Name,
				SkillName:       skillName,
				Version:         version,
				FrontmatterName: vs.SkillName,
				WinningSkill:    winner.SkillName,
				WinningBinding:  winner.SourceBinding,
			})
			continue
		}

		if len(acceptedBySkill) >= maxSkills {
			res.Overflowed = append(res.Overflowed, OverflowDetail{
				BindingName: b.Name,
				SkillName:   skillName,
			})
			continue
		}

		resolved := ResolvedSkill{
			SkillName:       skillName,
			Version:         version,
			SourceBinding:   b.Name,
			ImageReference:  imageRef,
			MountPath:       skillsMountPrefix + skillName,
			FrontmatterName: vs.SkillName,
			PullSecrets:     pullSecretNames(skill),
		}
		acceptedBySkill[skillName] = resolved
		acceptedByFrontmatter[vs.SkillName] = resolved
	}

	if len(acceptedBySkill) > 0 {
		res.Accepted = make([]ResolvedSkill, 0, len(acceptedBySkill))
		for _, s := range acceptedBySkill {
			res.Accepted = append(res.Accepted, s)
		}
		slices.SortFunc(res.Accepted, func(a, b ResolvedSkill) int {
			return cmp.Compare(a.SkillName, b.SkillName)
		})
	}

	slices.Sort(res.MissingSkills)
	slices.Sort(res.MissingVersions)

	return res
}

// Skill version validation states (Skill.status.versions[].state).
const (
	SkillVersionPending   = "Pending"
	SkillVersionValidated = "Validated"
	SkillVersionInvalid   = "Invalid"
)

// ValidationFor returns the validation result recorded for version when it
// applies to imageRef, or nil when there is none. A Validated result without a
// skillName is treated as Pending, since collisions cannot be checked.
func ValidationFor(skill *v1alpha1.Skill, version, imageRef string) *v1alpha1.SkillVersionStatus {
	for i := range skill.Status.Versions {
		vs := &skill.Status.Versions[i]
		if vs.Version != version || vs.Image != imageRef {
			continue
		}
		if vs.State == SkillVersionValidated && vs.SkillName == "" {
			return nil
		}
		return vs
	}
	return nil
}

func pullSecretNames(skill *v1alpha1.Skill) []string {
	if len(skill.Spec.ImagePullSecrets) == 0 {
		return nil
	}
	names := make([]string, 0, len(skill.Spec.ImagePullSecrets))
	for _, ref := range skill.Spec.ImagePullSecrets {
		names = append(names, ref.Name)
	}
	return names
}

// PodPullSecrets returns the deterministic pod imagePullSecrets for a catalog:
// the SkillCatalog's own Secrets in declared order, followed by the sorted,
// de-duplicated Secrets of every accepted Skill.
func PodPullSecrets(catalog *v1alpha1.SkillCatalog, accepted []ResolvedSkill) []corev1.LocalObjectReference {
	seen := make(map[string]struct{})
	var out []corev1.LocalObjectReference
	for _, ref := range catalog.Spec.ImagePullSecrets {
		if _, ok := seen[ref.Name]; ok {
			continue
		}
		seen[ref.Name] = struct{}{}
		out = append(out, corev1.LocalObjectReference{Name: ref.Name})
	}
	var fromSkills []string
	for _, s := range accepted {
		for _, name := range s.PullSecrets {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			fromSkills = append(fromSkills, name)
		}
	}
	slices.Sort(fromSkills)
	for _, name := range fromSkills {
		out = append(out, corev1.LocalObjectReference{Name: name})
	}
	return out
}

func bindingTargetsCatalog(b *v1alpha1.SkillBinding, catalogName string) bool {
	for _, ref := range b.Spec.CatalogRefs {
		if ref.Name == catalogName {
			return true
		}
	}
	return false
}

func compareBindings(a, b v1alpha1.SkillBinding) int {
	if !a.CreationTimestamp.Time.Equal(b.CreationTimestamp.Time) {
		if a.CreationTimestamp.Time.Before(b.CreationTimestamp.Time) {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.Name, b.Name)
}

func findSkillVersion(skill *v1alpha1.Skill, version string) (string, bool) {
	for _, v := range skill.Spec.Versions {
		if v.Version == version {
			return v.Image, true
		}
	}
	return "", false
}
