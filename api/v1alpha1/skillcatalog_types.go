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

// ServerConfig defines bounded workload overrides for the managed carton-server pod.
type ServerConfig struct {
	// resources overrides default CPU/memory requests and limits for the carton-server container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// SkillCatalogSpec defines the desired state of SkillCatalog.
type SkillCatalogSpec struct {
	// replicas is the desired number of carton-server pods (0 scales to zero).
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// maxSkills caps the number of distinct bound skills mounted into this catalog.
	// +optional
	// +kubebuilder:default=25
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	MaxSkills *int32 `json:"maxSkills,omitempty"`

	// imagePullSecrets lists Secrets in the same namespace for pulling private OCI skill images.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// server configures bounded pod workload overrides (image and log level remain operator-controlled).
	// +optional
	Server *ServerConfig `json:"server,omitempty"`
}

// BoundSkillStatus records a resolved Skill version projected onto a SkillCatalog Deployment.
type BoundSkillStatus struct {
	// name is the metadata.name of the bound Skill CR.
	Name string `json:"name"`

	// version is the bound version key from Skill.spec.versions.
	Version string `json:"version"`

	// sourceBinding is the earliest-ordered SkillBinding that selected this (name, version).
	SourceBinding string `json:"sourceBinding"`

	// imageReference is the resolved digest-pinned OCI image reference.
	ImageReference string `json:"imageReference"`

	// mountPath is the read-only container mount path (for example, /skills/<name>).
	MountPath string `json:"mountPath"`

	// skillName is the SKILL.md frontmatter.name of the bound version, unique
	// within the catalog.
	// +optional
	SkillName string `json:"skillName,omitempty"`

	// retained is true when this is the previously served version, kept
	// because the source binding's requested version cannot be mounted yet
	// (see retainedReason). Only an explicit unbinding stops serving it.
	// +optional
	Retained bool `json:"retained,omitempty"`

	// retainedReason is the source binding's target state explaining why its
	// requested version is not mounted (for example AwaitingValidation,
	// MissingPullCredentials or NameCollision).
	// +optional
	RetainedReason string `json:"retainedReason,omitempty"`
}

// SkillCatalogStatus defines the observed state of SkillCatalog.
type SkillCatalogStatus struct {
	// observedGeneration is the most recent metadata.generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// endpoint is the cluster-internal Streamable HTTP MCP URL for this catalog.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// readyReplicas is the number of ready carton-server pods observed on the managed Deployment.
	// +optional
	// +kubebuilder:default=0
	ReadyReplicas int32 `json:"readyReplicas"`

	// boundSkillCount is the number of distinct skills currently accepted for mounting.
	// +optional
	// +kubebuilder:default=0
	BoundSkillCount int32 `json:"boundSkillCount"`

	// boundSkills lists the resolved skills projected onto the managed Deployment.
	// +optional
	// +listType=map
	// +listMapKey=name
	BoundSkills []BoundSkillStatus `json:"boundSkills,omitempty"`

	// conditions represent the latest available observations of the SkillCatalog's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$')",message="SkillCatalog name must be an RFC 1035 DNS label (max 63 chars)"
// +kubebuilder:printcolumn:name="ENDPOINT",type="string",JSONPath=".status.endpoint"
// +kubebuilder:printcolumn:name="BOUND",type="integer",JSONPath=".status.boundSkillCount"
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="PROGRESSING",type="string",JSONPath=".status.conditions[?(@.type==\"Progressing\")].reason"
// +kubebuilder:printcolumn:name="HEALTH",type="string",JSONPath=".status.conditions[?(@.type==\"Degraded\")].reason"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// SkillCatalog is the Schema for the skillcatalogs API. Each SkillCatalog reconciles
// to a dedicated carton-server Deployment and ClusterIP Service.
type SkillCatalog struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of SkillCatalog.
	// +optional
	// +kubebuilder:default={}
	Spec SkillCatalogSpec `json:"spec,omitempty"`

	// status defines the observed state of SkillCatalog.
	// +optional
	Status SkillCatalogStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SkillCatalogList contains a list of SkillCatalog.
type SkillCatalogList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SkillCatalog `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SkillCatalog{}, &SkillCatalogList{})
		return nil
	})
}
