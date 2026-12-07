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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SkillReference identifies a specific Skill CR and version in the same namespace.
type SkillReference struct {
	// name is the metadata.name of the target Skill CR (immutable once created).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// version is the target version key in Skill.spec.versions (mutable for upgrades and rollbacks).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9._+-]{1,64}$"
	Version string `json:"version"`
}

// CatalogReference identifies a target SkillCatalog CR in the same namespace.
type CatalogReference struct {
	// name is the metadata.name of the target SkillCatalog CR.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// SkillBindingSpec defines the desired state of SkillBinding.
type SkillBindingSpec struct {
	// skillRef selects the Skill and version to bind; skillRef.name is immutable.
	// +kubebuilder:validation:XValidation:rule="self.name == oldSelf.name",message="skillRef.name is immutable"
	SkillRef SkillReference `json:"skillRef"`

	// catalogRefs is the map-keyed set of target SkillCatalogs in the same namespace.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	CatalogRefs []CatalogReference `json:"catalogRefs"`
}

// CatalogBindingStatus reports the projected binding outcome for a single target SkillCatalog.
type CatalogBindingStatus struct {
	// name is the target SkillCatalog metadata.name.
	Name string `json:"name"`

	// state is the binding state for this target catalog.
	// +kubebuilder:validation:Enum=Bound;Pending;SkillNotFound;VersionNotFound;CatalogNotFound;VersionConflict;MaxSkillsExceeded;MissingPullCredentials;AwaitingValidation;InvalidSkill;NameCollision
	State string `json:"state"`

	// reason is a machine-readable camelCase code explaining state.
	// +optional
	Reason string `json:"reason,omitempty"`

	// message is a human-readable diagnostic message for this target catalog.
	// +optional
	Message string `json:"message,omitempty"`
}

// SkillBindingStatus defines the observed state of SkillBinding.
type SkillBindingStatus struct {
	// observedGeneration is the most recent metadata.generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// boundTargets summarizes bound vs. total target catalogs (for example, "1/2").
	// +optional
	BoundTargets string `json:"boundTargets,omitempty"`

	// conditions represent the aggregate readiness of this SkillBinding.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// catalogStatuses reports per-catalog binding outcomes sorted by catalog name.
	// +optional
	// +listType=map
	// +listMapKey=name
	CatalogStatuses []CatalogBindingStatus `json:"catalogStatuses,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=.spec.skillRef.name
// +kubebuilder:selectablefield:JSONPath=.spec.skillRef.version
// +kubebuilder:printcolumn:name="SKILL",type="string",JSONPath=".spec.skillRef.name"
// +kubebuilder:printcolumn:name="VERSION",type="string",JSONPath=".spec.skillRef.version"
// +kubebuilder:printcolumn:name="TARGETS",type="string",JSONPath=".status.boundTargets"
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// SkillBinding is the Schema for the skillbindings API. Modeled on Kubernetes
// RoleBinding, it binds one (Skill, version) pair to one or more SkillCatalogs.
type SkillBinding struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired binding between a versioned Skill and target SkillCatalogs.
	Spec SkillBindingSpec `json:"spec"`

	// status defines the observed binding state across target SkillCatalogs.
	// +optional
	Status SkillBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SkillBindingList contains a list of SkillBinding.
type SkillBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SkillBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SkillBinding{}, &SkillBindingList{})
		return nil
	})
}
