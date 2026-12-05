# api

## Overview
Groups the Kubernetes CustomResourceDefinition (CRD) API schema versions for the `mcp.kraftr.tech` API group. It currently houses the `v1alpha1` API version defining `Skill`, `SkillBinding`, and `SkillCatalog` resources, their scheme registration helpers, and generated `runtime.Object` deep-copy implementations.

## Subdirectories & Boundaries
- `v1alpha1`: [./v1alpha1/README.md](./v1alpha1/README.md) - Defines the `mcp.kraftr.tech/v1alpha1` Kubernetes API types (`Skill`, `SkillBinding`, `SkillCatalog`, and their list/spec/status structs), `GroupVersion`/`SchemeBuilder`/`AddToScheme` registration, kubebuilder/CEL validation invariants, and `zz_generated.deepcopy.go` methods.
