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
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
)

const (
	// SkillPullSecretLabel opts a kubernetes.io/dockerconfigjson Secret in to
	// being referenced from Skill.spec.imagePullSecrets. Only Secrets carrying
	// this label with value SkillPullSecretLabelValue are cached and honored,
	// so a Skill publisher cannot borrow arbitrary namespace credentials.
	SkillPullSecretLabel = "mcp.kraftr.tech/skill-pull-secret" //nolint:gosec // G101: label key, not a credential.
	// SkillPullSecretLabelValue is the required SkillPullSecretLabel value.
	SkillPullSecretLabelValue = "true"

	dockerHubDomain = "docker.io"
)

// dockerHubAliases are registry keys that kubelet treats as Docker Hub.
var dockerHubAliases = map[string]struct{}{
	"docker.io":            {},
	"index.docker.io":      {},
	"registry-1.docker.io": {},
}

// CheckSkillPullCredentials verifies that, when skill declares
// spec.imagePullSecrets, at least one of them is an opted-in
// kubernetes.io/dockerconfigjson Secret with credentials matching the registry
// of imageRef. secretsByName holds the namespace Secrets visible to the
// operator. A Skill without imagePullSecrets is not checked: its image may be
// public or covered by catalog- or node-level credentials, which the operator
// cannot observe.
func CheckSkillPullCredentials(
	skill *v1alpha1.Skill,
	imageRef string,
	secretsByName map[string]*corev1.Secret,
) error {
	if skill == nil || len(skill.Spec.ImagePullSecrets) == 0 {
		return nil
	}

	host, repoPath := registryOf(imageRef)
	var problems []string
	for _, ref := range skill.Spec.ImagePullSecrets {
		secret := secretsByName[ref.Name]
		switch {
		case secret == nil:
			problems = append(problems, fmt.Sprintf("Secret %s not found or not labeled %s=%s",
				ref.Name, SkillPullSecretLabel, SkillPullSecretLabelValue))
			continue
		case secret.Labels[SkillPullSecretLabel] != SkillPullSecretLabelValue:
			problems = append(problems, fmt.Sprintf("Secret %s is not labeled %s=%s",
				ref.Name, SkillPullSecretLabel, SkillPullSecretLabelValue))
			continue
		case secret.Type != corev1.SecretTypeDockerConfigJson:
			problems = append(problems, fmt.Sprintf("Secret %s has type %s, want %s",
				ref.Name, secret.Type, corev1.SecretTypeDockerConfigJson))
			continue
		}

		keys, err := registryKeys(secret)
		if err != nil {
			problems = append(problems, fmt.Sprintf("Secret %s: %v", ref.Name, err))
			continue
		}
		for _, key := range keys {
			if registryKeyMatches(key, host, repoPath) {
				return nil
			}
		}
	}

	msg := fmt.Sprintf("no imagePullSecret of Skill %s has credentials for registry %s", skill.Name, host)
	if len(problems) > 0 {
		msg += " (" + strings.Join(problems, "; ") + ")"
	}
	return fmt.Errorf("%s", msg)
}

// registryOf splits a container image reference into its registry host and
// repository path, applying the Docker Hub defaults used by container runtimes
// ("busybox" -> "docker.io", "library/busybox").
func registryOf(imageRef string) (host, repoPath string) {
	name := imageRef
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	// Strip a tag (a ':' after the last '/').
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name = name[:i]
	}

	first, rest, found := strings.Cut(name, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		repoPath = name
		if !strings.Contains(repoPath, "/") {
			repoPath = "library/" + repoPath
		}
		return dockerHubDomain, repoPath
	}

	host = strings.ToLower(first)
	if _, ok := dockerHubAliases[host]; ok {
		host = dockerHubDomain
	}
	return host, rest
}

// registryKeys returns the registry keys of a kubernetes.io/dockerconfigjson Secret.
func registryKeys(secret *corev1.Secret) ([]string, error) {
	raw, ok := secret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return nil, fmt.Errorf("missing %s key", corev1.DockerConfigJsonKey)
	}
	var cfg struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", corev1.DockerConfigJsonKey, err)
	}
	keys := make([]string, 0, len(cfg.Auths))
	for k := range cfg.Auths {
		keys = append(keys, k)
	}
	return keys, nil
}

// registryKeyMatches reports whether a dockerconfigjson auths key applies to
// an image in host/repoPath, following kubelet's credential matching: the
// scheme is ignored, "*" matches exactly one DNS label, and a key path must be
// a prefix of the repository path.
func registryKeyMatches(key, host, repoPath string) bool {
	key = strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
	keyHost, keyPath, _ := strings.Cut(key, "/")
	keyHost = strings.ToLower(keyHost)
	if _, ok := dockerHubAliases[keyHost]; ok {
		keyHost = dockerHubDomain
		// Docker Hub keys conventionally carry an API path such as "/v1/".
		keyPath = ""
	}

	if !hostMatches(keyHost, host) {
		return false
	}

	keyPath = strings.Trim(keyPath, "/")
	if keyPath == "" {
		return true
	}
	return repoPath == keyPath || strings.HasPrefix(repoPath, keyPath+"/")
}

func hostMatches(pattern, host string) bool {
	patternName, patternPort, _ := strings.Cut(pattern, ":")
	hostName, hostPort, _ := strings.Cut(host, ":")
	if patternPort != hostPort {
		return false
	}
	patternLabels := strings.Split(patternName, ".")
	hostLabels := strings.Split(hostName, ".")
	if len(patternLabels) != len(hostLabels) {
		return false
	}
	for i := range patternLabels {
		if ok, err := path.Match(patternLabels[i], hostLabels[i]); err != nil || !ok {
			return false
		}
	}
	return true
}

// skillReferencesSecret reports whether skill lists secretName in spec.imagePullSecrets.
func skillReferencesSecret(skill *v1alpha1.Skill, secretName string) bool {
	for _, ref := range skill.Spec.ImagePullSecrets {
		if ref.Name == secretName {
			return true
		}
	}
	return false
}
