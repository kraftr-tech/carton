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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SkillVersion maps an immutable version identifier to a digest-pinned OCI skill image.
// +kubebuilder:validation:XValidation:rule="self.image == oldSelf.image",message="Published skill versions cannot be mutated in place; create a new version instead"
type SkillVersion struct {
	// version is the unique version key within this Skill (compatible with --field-selector).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9._+-]{1,64}$"
	Version string `json:"version"`

	// image is a digest-pinned OCI image reference (@sha256:<64 lowercase hex>).
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern="^[^\\s@]+@sha256:[a-f0-9]{64}$"
	Image string `json:"image"`
}

// SkillSpec defines the desired state of Skill.
type SkillSpec struct {
	// versions is the map-keyed list of published versions for this Skill.
	// +listType=map
	// +listMapKey=version
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Versions []SkillVersion `json:"versions"`

	// imagePullSecrets lists kubernetes.io/dockerconfigjson Secrets in the same namespace
	// holding credentials for this Skill's registry. Each Secret must carry the label
	// mcp.kraftr.tech/skill-pull-secret=true. When set, carton-operator only mounts a
	// version whose registry is covered by one of these Secrets, and adds them to the
	// imagePullSecrets of every SkillCatalog Deployment that mounts this Skill.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// SkillVersionStatus records the pre-mount validation outcome of one version's image.
type SkillVersionStatus struct {
	// version is the Skill.spec.versions key this result belongs to.
	Version string `json:"version"`

	// image is the digest-pinned image the result applies to. A result whose
	// image differs from the spec (version removed then re-added) is ignored.
	Image string `json:"image"`

	// state is the validation outcome.
	// +kubebuilder:validation:Enum=Pending;Validated;Invalid
	State string `json:"state"`

	// skillName is the SKILL.md frontmatter.name (the MCP URI authority) of a
	// Validated version, used to detect name collisions within a catalog.
	// +optional
	SkillName string `json:"skillName,omitempty"`

	// reason is a machine-readable CamelCase code for an Invalid or Pending state
	// (for example ValidationQueued, ValidationRunning, MissingPullCredentials,
	// InvalidSkill, LimitExceeded, ImagePullFailed, ValidationNotScheduled,
	// ValidationError).
	// +optional
	Reason string `json:"reason,omitempty"`

	// message is a human-readable diagnostic for an Invalid or Pending state.
	// +optional
	Message string `json:"message,omitempty"`

	// validator is the carton-server image that produced this result. Versions
	// referenced by a SkillBinding are revalidated when the operator's server
	// image changes; other versions keep their result.
	// +optional
	Validator string `json:"validator,omitempty"`

	// lastValidated is when the current result was recorded.
	// +optional
	LastValidated *metav1.Time `json:"lastValidated,omitempty"`
}

// SkillStatus defines the observed state of Skill.
type SkillStatus struct {
	// observedGeneration is the most recent metadata.generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// versions lists the validation result of every spec version, sorted by
	// version. Entries of versions removed from spec are dropped.
	// +optional
	// +listType=map
	// +listMapKey=version
	Versions []SkillVersionStatus `json:"versions,omitempty"`

	// validated summarizes validation as "<Validated versions>/<spec versions>".
	// +optional
	Validated string `json:"validated,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="VALIDATED",type="string",JSONPath=".status.validated"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// Skill is the Schema for the skills API. It declares a logical SEP-2640 skill
// and its digest-pinned OCI image versions. Its status records pre-mount
// validation results of referenced versions.
type Skill struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the published versions of Skill.
	Spec SkillSpec `json:"spec"`

	// status reports pre-mount validation results.
	// +optional
	Status SkillStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SkillList contains a list of Skill.
type SkillList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Skill `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Skill{}, &SkillList{})
		return nil
	})
}
