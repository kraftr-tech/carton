# api/v1alpha1 (`v1alpha1`)

## Overview
Package `v1alpha1` defines the Kubernetes API schema and CustomResourceDefinition (CRD) Go types for the `mcp.kraftr.tech` API group (`v1alpha1`). It provides the `Skill`, `SkillBinding`, and `SkillCatalog` namespaced resources, their list/spec/status types, scheme registration helpers, and generated `runtime.Object` deep-copy methods.

## Interface

### Group & Scheme Registration (`groupversion_info.go`)
- `GroupVersion`: `schema.GroupVersion{Group: "mcp.kraftr.tech", Version: "v1alpha1"}`
- `SchemeGroupVersion`: Alias for `GroupVersion`
- `SchemeBuilder`: `*runtime.SchemeBuilder` initialized with `metav1.AddToGroupVersion(scheme, GroupVersion)`
- `AddToScheme`: `SchemeBuilder.AddToScheme` function for registering `v1alpha1` types with a `runtime.Scheme`

### Skill Types (`skill_types.go`)
- `SkillVersion`: Struct `{ Version string; Image string }`
- `SkillSpec`: Struct `{ Versions []SkillVersion; ImagePullSecrets []corev1.LocalObjectReference }`
- `Skill`: Namespaced Kubernetes resource `{ metav1.TypeMeta; metav1.ObjectMeta; Spec SkillSpec }`
- `SkillList`: List type `{ metav1.TypeMeta; metav1.ListMeta; Items []Skill }`

### SkillBinding Types (`skillbinding_types.go`)
- `SkillReference`: Struct `{ Name string; Version string }`
- `CatalogReference`: Struct `{ Name string }`
- `SkillBindingSpec`: Struct `{ SkillRef SkillReference; CatalogRefs []CatalogReference }`
- `CatalogBindingStatus`: Struct `{ Name string; State string; Reason string; Message string }`
- `SkillBindingStatus`: Struct `{ ObservedGeneration int64; BoundTargets string; Conditions []metav1.Condition; CatalogStatuses []CatalogBindingStatus }`
- `SkillBinding`: Namespaced Kubernetes resource `{ metav1.TypeMeta; metav1.ObjectMeta; Spec SkillBindingSpec; Status SkillBindingStatus }`
- `SkillBindingList`: List type `{ metav1.TypeMeta; metav1.ListMeta; Items []SkillBinding }`

### SkillCatalog Types (`skillcatalog_types.go`)
- `ServerConfig`: Struct `{ Resources corev1.ResourceRequirements }`
- `SkillCatalogSpec`: Struct `{ Replicas *int32; MaxSkills *int32; ImagePullSecrets []corev1.LocalObjectReference; Server *ServerConfig }`
- `BoundSkillStatus`: Struct `{ Name string; Version string; SourceBinding string; ImageReference string; MountPath string }`
- `SkillCatalogStatus`: Struct `{ ObservedGeneration int64; Endpoint string; ReadyReplicas int32; BoundSkillCount int32; BoundSkills []BoundSkillStatus; Conditions []metav1.Condition }`
- `SkillCatalog`: Namespaced Kubernetes resource `{ metav1.TypeMeta; metav1.ObjectMeta; Spec SkillCatalogSpec; Status SkillCatalogStatus }`
- `SkillCatalogList`: List type `{ metav1.TypeMeta; metav1.ListMeta; Items []SkillCatalog }`

### DeepCopy Methods (`zz_generated.deepcopy.go`)
- `DeepCopyInto(*T)` and `DeepCopy() *T` on `BoundSkillStatus`, `CatalogBindingStatus`, `CatalogReference`, `ServerConfig`, `Skill`, `SkillBinding`, `SkillBindingList`, `SkillBindingSpec`, `SkillBindingStatus`, `SkillCatalog`, `SkillCatalogList`, `SkillCatalogSpec`, `SkillCatalogStatus`, `SkillList`, `SkillReference`, `SkillSpec`, and `SkillVersion`
- `DeepCopyObject() runtime.Object` on `Skill`, `SkillList`, `SkillBinding`, `SkillBindingList`, `SkillCatalog`, and `SkillCatalogList`

## Invariants
- **API Group & Code Generation (`groupversion_info.go`)**: Package is marked with `+kubebuilder:object:generate=true` and `+groupName=mcp.kraftr.tech`.
- **Skill Constraints (`skill_types.go`)**:
  - `Skill` is `Namespaced` and has no `/status` subresource in MVP v1 (prints `AGE` column).
  - `SkillSpec.Versions` uses `+listType=map` keyed by `version`, with `MinItems=1` and `MaxItems=50`.
  - `SkillSpec.ImagePullSecrets` is optional with `MaxItems=8`.
  - `SkillVersion` enforces CEL immutability `self.image == oldSelf.image` ("Published skill versions cannot be mutated in place; create a new version instead").
  - `SkillVersion.Version` requires `MinLength=1`, `MaxLength=64`, and pattern `^[a-zA-Z0-9._+-]{1,64}$`.
  - `SkillVersion.Image` requires `MaxLength=512` and digest-pinned OCI reference pattern `^[^\s@]+@sha256:[a-f0-9]{64}$`.
- **SkillBinding Constraints (`skillbinding_types.go`)**:
  - `SkillBinding` is `Namespaced`, enables `+kubebuilder:subresource:status`, and exposes selectable fields `.spec.skillRef.name` and `.spec.skillRef.version`.
  - `SkillBindingSpec.SkillRef` enforces CEL immutability `self.name == oldSelf.name` ("skillRef.name is immutable").
  - `SkillReference.Name` and `CatalogReference.Name` require `MinLength=1`, `MaxLength=253`; `SkillReference.Version` requires `MinLength=1`, `MaxLength=64`, pattern `^[a-zA-Z0-9._+-]{1,64}$`.
  - `SkillBindingSpec.CatalogRefs` uses `+listType=map` keyed by `name`, with `MinItems=1` and `MaxItems=50`.
  - `CatalogBindingStatus.State` is restricted to enum values `Bound`, `Pending`, `SkillNotFound`, `VersionNotFound`, `CatalogNotFound`, `VersionConflict`, `MaxSkillsExceeded`, and `MissingPullCredentials`.
  - `SkillBindingStatus.Conditions` (`+listType=map`, `type`) and `SkillBindingStatus.CatalogStatuses` (`+listType=map`, `name`) are optional map-keyed lists.
- **SkillCatalog Constraints (`skillcatalog_types.go`)**:
  - `SkillCatalog` is `Namespaced`, enables `+kubebuilder:subresource:status`, defaults `Spec` (`+optional`, `+kubebuilder:default={}`), and enforces CEL validation on `.metadata.name` matching RFC 1035 DNS label `^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$` (max 63 chars).
  - `SkillCatalogSpec.Replicas` is optional with default `1` and `Minimum=0`.
  - `SkillCatalogSpec.MaxSkills` is optional with default `25`, `Minimum=1`, and `Maximum=50`.
  - `SkillCatalogStatus.ReadyReplicas` and `BoundSkillCount` are optional with default `0`; `BoundSkills` (`name`) and `Conditions` (`type`) are optional map-keyed lists.
- **Generated DeepCopy Contract (`zz_generated.deepcopy.go`)**:
  - File is gated by `//go:build !ignore_autogenerated`.
  - All `DeepCopyInto(out)` methods assume non-nil receiver and non-nil `out`; `DeepCopy()` returns `nil` for a `nil` receiver; `DeepCopyObject()` returns untyped `nil` when `DeepCopy()` returns `nil`.

## Side Effects
- Package initialization (`init()` in `skill_types.go`, `skillbinding_types.go`, and `skillcatalog_types.go`) mutates the package-level `SchemeBuilder` by registering `&Skill{}`, `&SkillList{}`, `&SkillBinding{}`, `&SkillBindingList{}`, `&SkillCatalog{}`, and `&SkillCatalogList{}` for `GroupVersion`.

## Verification
- Run: `go test ./api/...` (or `go test ./...` from repository root)
