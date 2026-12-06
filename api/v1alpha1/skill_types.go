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

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// Skill is the Schema for the skills API. It declares a logical SEP-2640 skill
// and its digest-pinned OCI image versions, with no status subresource in MVP v1.
type Skill struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the published versions of Skill.
	Spec SkillSpec `json:"spec"`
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
