# Carton

Kubernetes-native distribution system for AI coding agent skills implementing the Model Context Protocol (MCP) Skills Extension (**SEP-2640**, capability `io.modelcontextprotocol/skills`, Beta).

> **Status**: Phase 2 of 4 done: the toolchain, standalone `carton-server`, and `v1alpha1` CRD schemas/manifests (`Skill`, `SkillCatalog`, `SkillBinding`) are in place. The operator controllers (Phase 3) are not implemented yet. See [docs/designs/carton.md](docs/designs/carton.md).

## Overview

Carton replaces ad-hoc workstation skill syncing with declarative Kubernetes governance using a single Go module (`github.com/kraftr-tech/carton`) producing two container images:

1. **`carton-operator`** (`mcp.kraftr.tech/v1alpha1`): A `controller-runtime` / Kubebuilder operator managing three namespace-scoped Custom Resource Definitions (CRDs):
   - **`Skill`**: Declares a logical skill and its digest-pinned OCI versions (`spec.versions[]`, `@sha256:...`). Built-in CRD CEL validation prevents single-step in-place digest mutation. No skill payloads are stored in etcd.
   - **`SkillCatalog`**: Declares a domain-scoped MCP HTTP endpoint (`1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service`) bounded by `maxSkills` (default `25`, max `50`).
   - **`SkillBinding`**: Modeled on Kubernetes `RoleBinding` (`1 skillRef.{name, version}` -> `N catalogRefs[]`, evaluated as an idempotent union). `skillRef.name` is immutable while `skillRef.version` is mutable, enabling RBAC-separated version pinning and native `--field-selector` exposure audits via CRD `selectableFields`.
2. **`carton-server`**: A common compiled Go MCP server image shared across all `SkillCatalog` Deployments. Bound `Skill` OCI images are mounted read-only via Kubernetes native OCI Image Volumes (`volumes[].image`, KEP-4639). The server validates and indexes mounted directories once at startup, quarantines malformed or name-colliding skills (failing `/readyz` on any quarantine so `maxUnavailable: 0` rollouts halt before replacing healthy pods), and serves stateless MCP Streamable HTTP (`POST /mcp`).

## Prerequisites

### Cluster & Container Runtime

- **Kubernetes**: `>= 1.33` with the `ImageVolume` feature gate enabled, or `>= 1.36` (GA)
- **Container Runtime**: `containerd >= 2.1` or `CRI-O >= 1.31`

Verify cluster and CRI versions before installing:

```bash
kubectl version
kubectl get nodes -o custom-columns=NAME:.metadata.name,VERSION:.status.nodeInfo.kubeletVersion,CRI:.status.nodeInfo.containerRuntimeVersion
```

### Skill OCI Image Contract

Skill images must be standard OCI images with tar filesystem layers (for example, `FROM scratch`; not raw non-tar OCI artifact blobs) placing `SKILL.md` at `/` with files readable by UID/GID `65532`:

- Max `512` regular files and `16 MiB` total uncompressed size per skill (including `SKILL.md`)
- Max `2,048` visited filesystem entries and directory depth `<= 32`
- No symlinks or non-regular files (sockets, FIFOs, devices)
- Valid UTF-8 `SKILL.md` with YAML frontmatter containing `name` (`^[a-z0-9]+(-[a-z0-9]+)*$`, `<= 64` chars) and non-whitespace `description` (`<= 1,024` runes)

`Skill.metadata.name` sets the pod mount directory (`/skills/<skill.Name>`) while `SKILL.md` `frontmatter.name` defines the `skill://<name>/...` MCP URI authority; `carton-server` logs the mapping at startup.

### Local Development Toolchain

Tool versions are pinned with [`mise`](https://mise.jdx.dev/) (`mise.toml` / `mise.lock`) and tasks run through [`Taskfile.yml`](https://taskfile.dev/):

- Go `1.27.4`, `kubebuilder` `4.16.0`, `kustomize` `5.8.3`, `task` `3.55.0`, `golangci-lint` `2.15.0`, `kubectl` `1.36.7`, `kind` `0.33.0`, `controller-gen` `v0.21.0`, `setup-envtest` (`release-0.24` commit `9bde55fd9c4c`).

```bash
mise install          # provision the pinned toolchain
task test lint        # unit tests (race + coverage) and golangci-lint
task run-server       # serve examples/skills: MCP on 127.0.0.1:8080/mcp, admin on 127.0.0.1:9090
claude mcp add --transport http carton-local http://127.0.0.1:8080/mcp
```

## Planned Workflow (After Phase 3)

### Build, Test & Deploy

```bash
# Generate DeepCopy, RBAC, and CRD manifests
task generate manifests

# Run unit tests and linters
task test lint

# Run envtest integration tests (defaults to ENVTEST_K8S_VERSION=1.36.x)
task test-integration

# Build operator and server binaries
task build-operator build-server

# Install CRDs and deploy carton-operator into namespace carton-system
task install deploy

# Apply sample Namespace (platform-skills) and sample Skill / SkillCatalog / SkillBinding CRs
kubectl apply -k config/samples/
```

### Governance & Exposure Audits

```bash
# Inspect catalogs and resolved status
kubectl get skillcatalogs -n platform-skills

# Audit everywhere a skill (or specific version) is exposed via CRD selectableFields
kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=sql-review
kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=sql-review,spec.skillRef.version=1.0.0
```

### Persona RBAC Mapping

Carton retains Kubebuilder's generated per-CRD ClusterRoles (`config/rbac/*_{admin,editor,viewer}_role.yaml`) to separate duties via namespace `RoleBinding`s:

| Persona | Recommended ClusterRole(s) | Scope |
| :--- | :--- | :--- |
| **Skill Publisher** | `skill-editor-role` | Publish and version `Skill` CRs |
| **Platform Engineer** | `skillcatalog-editor-role` | Manage `SkillCatalog` instances and resources |
| **Domain Governor** | `skillbinding-editor-role` | Bind skills and upgrade pinned versions |
| **Auditor** | `skill-viewer-role`, `skillcatalog-viewer-role`, `skillbinding-viewer-role` | Read-only exposure inspection |

## Connecting Claude Code

### Local Development & Smoke Testing

For local testing only, forward the `ClusterIP` Service (port `8080`) and register the catalog in Claude Code:

```bash
kubectl port-forward -n platform-skills svc/data-engineering 8080:8080
claude mcp add --transport http data-engineering http://127.0.0.1:8080/mcp
```

> **Note**: Disable or remove conflicting local Claude Code skill folders when connecting to a managed `SkillCatalog` to avoid local-vs-MCP skill name collisions. During a rolling version upgrade, clients encountering a SHA-256 mismatch or `-32602` error on cached manifests recover by refetching `skills/get` or `skills/list`.

### Production Exposure & Hardening

- **Do not use `kubectl port-forward` in production**: granting `pods/portforward` RBAC in a catalog namespace bypasses `NetworkPolicy`, reaches both `:8080` and pod-internal `:9090`, and drops tunnels when target pods restart during rolling updates.
- Expose catalogs via an in-cluster `Ingress` or Gateway API `HTTPRoute` paired with `NetworkPolicy` restricting `:8080` to authorized clients and `:9090` (`/healthz`, `/readyz`, `/metrics`) to metrics scrapers.
- Restrict allowed OCI registries using a Kubernetes native `ValidatingAdmissionPolicy` (CEL, GA in Kubernetes 1.30+) matching `Skill.spec.versions[].image` against approved registry prefixes.

## SRE Triage Quick Reference

| Symptom | Where to Inspect | Action |
| :--- | :--- | :--- |
| **`SkillNotFound` / `VersionNotFound` / `UnresolvedBindings`** | `kubectl describe skillbinding <name> -n platform-skills` and `SkillCatalog` `Degraded` condition | Restore missing `Skill`/version or update/remove the referencing `SkillBinding` |
| **`VersionConflict`** | `SkillBinding.status.catalogStatuses[]` (`sourceBinding` identifies the winner) and `SkillCatalog` Events | Align bindings on one version or remove the conflicting `SkillBinding` |
| **`MaxSkillsExceeded`** | `SkillCatalog.status.boundSkillCount` and `SkillBinding.status` | Raise `SkillCatalog.spec.maxSkills` (up to `50`) or unbind unused skills |
| **Quarantined Skill / `RolloutStalled`** | Surge pod `ERROR` logs (`mount_name`, `reason`, `sub_reason`, `detail`) and `:9090/metrics` (`carton_skills_quarantined{reason}`) | Fix the malformed or colliding OCI skill image (or unbind it); existing healthy replicas stay serving while `/readyz` returns `503` on the surge pod |
| **`ImagePullBackOff` / `RolloutStalled`** | `kubectl describe pod -n platform-skills -l app.kubernetes.io/instance=<catalog>` | Verify digest exists in registry and `SkillCatalog.spec.imagePullSecrets` is valid |

## Implementation Roadmap

1. **Phase 1** (done): `kubebuilder init`, `mise.toml` / `Taskfile.yml` / `.golangci.yml`, and standalone `carton-server` (`internal/skills`, `internal/mcpserver`, `internal/httpserver`, `cmd/server`).
2. **Phase 2** (done): `Skill`, `SkillCatalog`, and `SkillBinding` CRD schemas (`api/v1alpha1/`), OpenAPI/CEL markers, DeepCopy codegen, CRD manifests, per-CRD RBAC roles, and `config/samples/`.
3. **Phase 3**: Deterministic resolver, `SkillCatalogReconciler`, `SkillBindingReconciler`, `cmd/operator`, Kustomize manifests, and `envtest` integration tests.
4. **Phase 4**: Multi-arch distroless Dockerfiles (`Dockerfile.operator`, `Dockerfile.server`) and end-to-end verification on Kubernetes 1.33+/1.36+ with Claude Code.

## Documentation

- **Architecture & Detailed Design**: [docs/designs/carton.md](docs/designs/carton.md)
- **Predecessor Ideation Brief**: [docs/designs/concepts_brief.md](docs/designs/concepts_brief.md)

## License

Copyright 2026 Kraftr. Licensed under the [Apache License, Version 2.0](LICENSE).
