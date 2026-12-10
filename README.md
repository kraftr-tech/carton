# Carton

Kubernetes-native distribution system for AI coding agent skills implementing the Model Context Protocol (MCP) Skills Extension (**SEP-2640**, capability `io.modelcontextprotocol/skills`, Beta).

## Overview

Carton replaces ad-hoc workstation skill syncing with declarative Kubernetes governance using a single Go module (`github.com/kraftr-tech/carton`) producing two multi-arch distroless container images:

1. **`carton-operator`** (`mcp.kraftr.tech/v1alpha1`): A `controller-runtime` / Kubebuilder operator managing three namespace-scoped Custom Resource Definitions (CRDs):
   - **`Skill`**: Declares a logical skill and its digest-pinned OCI versions (`spec.versions[]`, `@sha256:...`). Built-in CRD CEL validation prevents single-step in-place digest mutation. No skill payloads are stored in etcd.
   - **`SkillCatalog`**: Declares a domain-scoped MCP HTTP endpoint (`1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service`) bounded by `maxSkills` (default `25`, max `50`).
   - **`SkillBinding`**: Modeled on Kubernetes `RoleBinding` (`1 skillRef.{name, version}` -> `N catalogRefs[]`, evaluated as an idempotent union). `skillRef.name` is immutable while `skillRef.version` is mutable, enabling RBAC-separated version pinning and native `--field-selector` exposure audits via CRD `selectableFields`.
2. **`carton-server`**: A common compiled Go MCP server image shared across all `SkillCatalog` Deployments. Bound `Skill` OCI images are mounted read-only via Kubernetes native OCI Image Volumes (`volumes[].image`, KEP-4639). Before a version is mounted, the operator validates it once in a short-lived `Job` running `carton-server validate` against that image alone, records the outcome (`Validated` with its `frontmatter.name`, or `Invalid` with a reason) on `Skill.status.versions[]`, and excludes invalid versions and `frontmatter.name` collisions from catalogs. The server still validates and indexes mounted directories once at startup, quarantines malformed or name-colliding skills (failing `/readyz` on any quarantine so `maxUnavailable: 0` rollouts halt before replacing healthy pods), and serves stateless MCP Streamable HTTP (`POST /mcp`).

## Subdirectories & System Boundaries

- **api**: [./api/README.md](./api/README.md) — `mcp.kraftr.tech/v1alpha1` Kubernetes CRD API types (`Skill`, `SkillBinding`, `SkillCatalog`), scheme registration (`GroupVersion`, `SchemeBuilder`, `AddToScheme`), kubebuilder/CEL validation invariants, and generated `DeepCopy` methods ([./api/v1alpha1/README.md](./api/v1alpha1/README.md)).
- **cmd**: [./cmd/README.md](./cmd/README.md) — Executable `package main` entrypoints for `carton-operator` ([./cmd/operator/README.md](./cmd/operator/README.md)) and `carton-server` ([./cmd/server/README.md](./cmd/server/README.md)).
- **examples**: [./examples/README.md](./examples/README.md) — Sample SEP-2640 skill definitions (`hello-carton`) and bundled script package ([./examples/skills/README.md](./examples/skills/README.md)).
- **internal**: [./internal/README.md](./internal/README.md) — Private Go packages implementing Kubernetes reconcilers and deterministic binding resolution (`controller`), HTTP admin/MCP transport (`httpserver`), SEP-2640 protocol handlers (`mcpserver`), and `*os.Root`-confined skill loading/quarantine (`skills`).

## Global Invariants

- **CRD Schema & Immutability (`api/v1alpha1`)**: `SkillVersion` enforces CEL immutability (`self.image == oldSelf.image`) and digest-pinned OCI references (`^[^\s@]+@sha256:[a-f0-9]{64}$`, max 512 chars); `SkillBindingSpec.SkillRef` enforces `self.name == oldSelf.name`; `SkillCatalog.metadata.name` enforces RFC 1035 DNS labels (`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`, max 63 chars); `SkillCatalogSpec.MaxSkills` defaults to `25` (`1..50`) and `Replicas` defaults to `1` (`>= 0`).
- **Admission Policies (`config/admission`)**: Seven `ValidatingAdmissionPolicy` objects (no webhook) reject, in the request's namespace, deleting a `Skill` or removing a `Skill` version still referenced by a `SkillBinding`, binding an undeclared or `Invalid` version, binding two versions of one `Skill` to a common catalog, binding beyond a catalog's `maxSkills` or lowering `maxSkills` below `status.boundSkillCount`, and deleting or unlabeling a pull Secret still listed by a `Skill`. Requests in terminating namespaces are exempt; references to a `Skill` or `SkillCatalog` that does not exist are allowed.
- **Deterministic Resolution & Workload Projection (`internal/controller`, `cmd/operator`)**: `ResolveForCatalog` orders competing `SkillBinding`s deterministically by `(CreationTimestamp.Time, Name)`, assigns mount paths `"/skills/" + skillName` and 18-character DNS-1123 volume labels (`VolumeNameForSkill`), enforces `MaxSkills` capacity (`DefaultMaxSkills = 25`), and projects accepted bindings onto owned `apps/v1` `Deployment` (`RollingUpdate` with `MaxUnavailable=0`, `MaxSurge=1`, non-root `UID/GID 65532`, `ReadOnlyRootFilesystem=true`, read-only OCI `Image` volumes) and `ClusterIP` `Service` (`:8080`) resources. `cmd/operator` restricts `Deployment` and `Service` informer caches to `controller.ManagedByLabel == controller.ManagedByValue`.
- **Skill Validation, Confinement & Readiness Gating (`internal/skills`, `cmd/server`)**: `skills.LoadDir` enforces per-skill ceilings (`MaxVisitedEntriesPerSkill = 2048`, `MaxDirDepth = 32`, `MaxFilesPerSkill = 512`, `MaxBytesPerSkill = 16 MiB`), quarantines symlinks, non-regular files, invalid/binary `SKILL.md` manifests, and cross-mount `frontmatter.name` collisions, and confines reads via `*os.Root`. `cmd/server` starts the admin HTTP listener before `skills.LoadDir` and calls `admin.SetReady(true)` only when `len(catalog.Quarantined()) == 0`.
- **MCP Transport, Protocol Bounds & Shutdown (`internal/httpserver`, `internal/mcpserver`, `cmd/server`)**: `NewMCPServer` serves stateless JSON-response Streamable HTTP at `/mcp` (`MaxRequestBodyBytes = 1 MiB`), rejects non-empty `Origin` headers with `403`, and caps concurrency via `limitInFlight` (`DefaultMaxInFlight = 16`, returning `503` + `Retry-After: 1`). `mcpserver` clamps `PageSize <= 25`, gates resource reads `> 256 KiB` with `MaxConcurrentLargeReads` (`default 2`, returning `CodeServerBusy = -32000` on timeout), and clamps Prometheus label cardinality via `ClampMethod` and `ErrorCode`. `cmd/server` drains in order: `admin.SetReady(false)` -> MCP server (`15s`) -> Admin server (`5s`) -> `catalog.Close()`.

## Global Side Effects

- **Kubernetes API & Events (`api/v1alpha1`, `cmd/operator`, `internal/controller`)**: `api/v1alpha1` `init()` registers `Skill`, `SkillBinding`, and `SkillCatalog` on `SchemeBuilder`; `carton-operator` reads CRDs, Secrets labeled `mcp.kraftr.tech/skill-pull-secret=true`, and the status of the pods of its own skill validation `Job`s (for validation reports in termination messages; never over the network), creates/updates owned `apps/v1.Deployment` and `core/v1.Service` objects, creates and deletes `batch/v1.Job` objects owned by `Skill`s, updates `Skill.status`, `SkillBinding.status` and `SkillCatalog.status`, emits `Normal`/`Warning` Kubernetes events, and exposes operator metrics (`:8080`) and health probes (`:8081`).
- **Filesystem & Open Handles (`internal/skills`, `cmd/server`)**: `skills.init()` registers MIME extension types; `skills.LoadDir` traverses `--skills-dir` and retains open `*os.Root` directory handles for healthy skills until `Catalog.Close()`.
- **Network Sockets, Logs & Telemetry (`cmd/server`, `internal/httpserver`, `internal/mcpserver`)**: `carton-server` binds TCP sockets on `--admin-addr` (`:9090`) and `--mcp-addr` (`:8080`), emits structured JSON `slog` logs to `stdout`, and mutates Prometheus metrics (`mcp_requests_total`, `mcp_request_duration_seconds`, `http_response_bytes`, `carton_skills_loaded`, `carton_skills_quarantined`) on a dedicated `prometheus.Registry`.
- **Sample Script Output (`examples/skills/hello-carton/scripts`)**: `greet.sh` writes greeting output to `stdout`.

## System Verification

- Run: `go test ./...`
- Run (unit tests with race detector & coverage): `task test`
- Run (envtest integration): `go test -tags=integration -race ./internal/controller/...` (or `task test-integration`)

## Prerequisites

### Cluster & Container Runtime

- **Kubernetes**: `>= 1.33` with the `ImageVolume` feature gate enabled, or `>= 1.36` (GA)
- **Container Runtime**: `containerd >= 2.1` or `CRI-O >= 1.31`

Verify cluster and CRI versions before installing:

```bash
kubectl version
kubectl get nodes -o custom-columns=NAME:.metadata.name,VERSION:.status.nodeInfo.kubeletVersion,CRI:.status.nodeInfo.containerRuntimeVersion
```

On Kubernetes `1.33`–`1.35`, confirm the `ImageVolume` feature gate is enabled on both `kube-apiserver` and `kubelet`. On Kubernetes `>= 1.36`, `ImageVolume` is GA and enabled by default.

### Skill OCI Image Contract

Skill images must be standard OCI images with tar filesystem layers (for example, `FROM scratch`; not raw non-tar OCI artifact blobs) placing `SKILL.md` at `/` with files readable by UID/GID `65532`:

- Max `512` regular files and `16 MiB` total uncompressed size per skill (including `SKILL.md`)
- Max `2,048` visited filesystem entries and directory depth `<= 32`
- No symlinks or non-regular files (sockets, FIFOs, devices)
- Valid UTF-8 `SKILL.md` with YAML frontmatter containing `name` (`^[a-z0-9]+(-[a-z0-9]+)*$`, `<= 64` chars) and non-whitespace `description` (`<= 1,024` runes)

`Skill.metadata.name` sets the pod mount directory (`/skills/<skill.Name>`) while `SKILL.md` `frontmatter.name` defines the `skill://<name>/...` MCP URI authority; `carton-server` logs the mapping at startup (`mount_name` -> `skill_name`).

Example `Dockerfile` packaging [examples/skills/hello-carton](examples/skills/hello-carton):

```dockerfile
FROM scratch
COPY --chmod=0555 . /
```

Build, push, and capture the immutable digest for `Skill.spec.versions[].image`:

```bash
docker build -t ghcr.io/acme/skills/hello-carton:1.0.0 -f Dockerfile.skill examples/skills/hello-carton
docker push ghcr.io/acme/skills/hello-carton:1.0.0
docker inspect --format='{{index .RepoDigests 0}}' ghcr.io/acme/skills/hello-carton:1.0.0
```

### Private Skill Registries

Kubelet pulls skill images with the catalog pod's `imagePullSecrets`; neither `carton-operator` nor `carton-server` contacts the registry. Declare credentials on the `Skill` that needs them, so a catalog never has to know where its skills come from:

```bash
kubectl -n platform-skills create secret docker-registry ghcr-acme-skills \
  --docker-server=ghcr.io --docker-username=<user> --docker-password=<token>
# Opt the Secret in for Skill pulls (required).
kubectl -n platform-skills label secret ghcr-acme-skills mcp.kraftr.tech/skill-pull-secret=true
```

```yaml
apiVersion: mcp.kraftr.tech/v1alpha1
kind: Skill
metadata:
  name: sql-review
  namespace: platform-skills
spec:
  imagePullSecrets:
    - name: ghcr-acme-skills
  versions:
    - version: 1.0.0
      image: ghcr.io/acme/skills/sql-review@sha256:...
```

- **Projection**: every `SkillCatalog` mounting the Skill adds its Secrets to the pod's `imagePullSecrets`, after the catalog's own `spec.imagePullSecrets` (still used for the server image and for credentials shared by the whole catalog).
- **Opt-in label**: only `kubernetes.io/dockerconfigjson` Secrets labeled `mcp.kraftr.tech/skill-pull-secret=true` are honored. This stops a Skill publisher from borrowing namespace credentials they cannot read to pull, and then read over MCP, a private image. Labeling needs `update` on Secrets, which `carton-skill-editor-role` does not grant.
- **Credential gate**: when a Skill declares `imagePullSecrets`, the operator mounts a version only if one of the Secrets has an `auths` entry matching its registry (kubelet rules: `*` matches one DNS label, ports must match, a key path must prefix the repository). Otherwise the `SkillBinding` reports `MissingPullCredentials`, the catalog reports `Degraded=True` (`MissingPullCredentials`), and the rest of the catalog keeps rolling out. Fixing or labeling the Secret re-admits the Skill automatically.
- **Limits**: a Skill without `imagePullSecrets` is not checked (public images and node-level credentials such as kubelet credential providers or workload identity remain supported), and the gate cannot detect an expired or under-privileged token. The operator holds cluster-wide `get/list/watch` on Secrets but only caches labeled ones.

### Local Development Toolchain

Tool versions are pinned with [`mise`](https://mise.jdx.dev/) (`mise.toml` / `mise.lock`) and tasks run through [`Taskfile.yml`](https://taskfile.dev/):

- Go `1.27.4`, `kubebuilder` `4.16.0`, `kustomize` `5.8.3`, `task` `3.55.0`, `golangci-lint` `2.15.0`, `kubectl` `1.36.7`, `kind` `0.33.0`, `controller-gen` `v0.21.0`, `setup-envtest` (`release-0.24`).

```bash
mise install          # provision the pinned toolchain
task test lint        # unit tests (race + coverage) and golangci-lint
task run-server       # serve examples/skills: MCP on 127.0.0.1:8080/mcp, admin on 127.0.0.1:9090
claude mcp add --transport http carton-local http://127.0.0.1:8080/mcp
```

To run the full stack (operator, `SkillCatalog` Deployment and OCI Image Volume skills) on a local cluster, follow [docs/local-kind.md](docs/local-kind.md).

## Build, Test & Deploy

### Codegen, Tests & Binaries

```bash
# Generate DeepCopy, RBAC, and CRD manifests
task generate manifests

# Run unit tests (race + coverage) and static analysis
task test lint

# Run envtest integration tests (defaults to ENVTEST_K8S_VERSION=1.36.x)
task test-integration

# Build local binaries into bin/
task build-operator build-server
```

### Container Images (Single-Arch & Multi-Arch)

```bash
# Local single-arch images (ghcr.io/kraftr-tech/carton-{operator,server}:dev)
task docker-build-operator docker-build-server

# Multi-arch distroless images (linux/amd64 + linux/arm64)
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION="$VERSION" \
  -f Dockerfile.operator \
  -t ghcr.io/kraftr-tech/carton-operator:"$VERSION" --push .

docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION="$VERSION" \
  -f Dockerfile.server \
  -t ghcr.io/kraftr-tech/carton-server:"$VERSION" --push .
```

Pushing a `v*` tag whose commit is on `main` automatically builds and publishes both multi-arch images (`ghcr.io/kraftr-tech/carton-operator` and `ghcr.io/kraftr-tech/carton-server`) to GHCR via [`.github/workflows/ci.yml`](.github/workflows/ci.yml) once all CI checks pass.

### Install & Deploy

```bash
# Install CRDs and deploy carton-operator into namespace carton-system
task install deploy

# Apply sample Namespace (platform-skills) and sample Skill / SkillCatalog / SkillBinding CRs
# (replace the placeholder digest in config/samples/skill.yaml with a real pushed skill digest first)
kubectl apply -k config/samples/

# Remove operator or CRDs
task undeploy uninstall
```

## Governance, RBAC & Exposure Audits

### Persona RBAC Mapping

Carton ships Kubebuilder's generated per-CRD ClusterRoles in `config/rbac/*_{admin,editor,viewer}_role.yaml` (installed with `task deploy`) so platform teams can separate duties via namespace-scoped `RoleBinding`s:

| Persona | Recommended ClusterRole(s) | Scope |
| :--- | :--- | :--- |
| **Skill Publisher** | `carton-skill-editor-role` | Publish and version `Skill` CRs |
| **Platform Engineer** | `carton-skillcatalog-editor-role` | Manage `SkillCatalog` instances and pod resource overrides |
| **Domain Governor** | `carton-skillbinding-editor-role` | Bind skills to catalogs and upgrade pinned versions |
| **Auditor** | `carton-skill-viewer-role`, `carton-skillcatalog-viewer-role`, `carton-skillbinding-viewer-role` | Read-only exposure inspection |

> Note: `config/default/kustomization.yaml` applies `namePrefix: carton-` to ClusterRole names (for example, `skill-editor-role` becomes `carton-skill-editor-role`).

Example namespace `RoleBinding` granting a governance group permission to manage `SkillBinding` objects in `platform-skills`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: domain-governors
  namespace: platform-skills
subjects:
  - kind: Group
    name: domain-governors@example.com
    apiGroup: rbac.authorization.k8s.io
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: carton-skillbinding-editor-role
```

### Exposure Audit Commands

```bash
# Inspect catalogs, endpoints, bound counts, and Ready status
kubectl get skillcatalogs -n platform-skills

# Audit everywhere a skill (or a specific version) is exposed via CRD selectableFields
kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=sql-review
kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=sql-review,spec.skillRef.version=1.0.0

# Inspect resolved boundSkills (including sourceBinding and mountPath)
kubectl get skillcatalog data-engineering -n platform-skills -o yaml
```

## Connecting MCP Clients

Each catalog serves its skills two ways on the same `/mcp` endpoint:

- **SEP-2640** (`io.modelcontextprotocol/skills`): `skills/list`, `skills/get`, and `resources/read` over `skill://` URIs, for clients that implement the extension.
- **Compatibility tools**, for clients that only use core MCP primitives (for example T3 Code, which ignores servers without tools): `list_skills`, `get_skill` (by skill name), and `read_skill_file` (by `skill://` URI), all read-only, plus server `instructions` telling the model to use them. `resources/list` also lists each skill's `SKILL.md`. Disable the tools with `carton-server --compat-tools=false`. See [compat-tools.md](docs/designs/compat-tools.md).

### Local Development & Smoke Testing

For local development and smoke testing only, forward the catalog `ClusterIP` `Service` (port `8080`) and register the endpoint in your MCP client as a Streamable HTTP server, for example in Claude Code:

```bash
kubectl port-forward -n platform-skills svc/data-engineering 8080:8080
claude mcp add --transport http data-engineering http://127.0.0.1:8080/mcp
```

### Local-Skill Migration & Rolling-Update Refetch Behavior

- **Local skill name collisions**: When migrating developers from ad-hoc local Claude Code skill directories to a managed `SkillCatalog`, instruct them to disable or remove conflicting local skill folders with the same `name` so the managed MCP skill is used unambiguously.
- **Rolling-update mixed-version window**: Because SEP-2640 `skill://<name>/<relpath>` URIs are unversioned and stateless HTTP balances requests across replicas, a client reading files mid-rollout (or honoring cached `ttlMs: 60000` manifests afterward) may observe a SHA-256 digest mismatch or JSON-RPC `-32602` error. Refetching `skills/get` or `skills/list` resolves the mismatch once the rollout converges.

### Production Exposure & Hardening

- **Do not use `kubectl port-forward` in production**: granting `pods/portforward` RBAC in a catalog namespace bypasses `NetworkPolicy`, exposes both `:8080` and pod-internal `:9090`, and drops tunnels when target pods restart during rolling updates.
- **Ingress / Gateway API + `NetworkPolicy`**: Expose catalogs over an in-cluster `Ingress` or Gateway API `HTTPRoute` paired with a `NetworkPolicy` isolating `:8080` (`/mcp`) to authorized client namespaces and `:9090` (`/healthz`, `/readyz`, `/metrics`) to Prometheus scrapers.
- **Approved OCI Registry Allowlist (`ValidatingAdmissionPolicy`)**: Because kubelet pulls OCI Image Volumes before `carton-server` runs, restrict `Skill.spec.versions[].image` to approved internal registries using a Kubernetes native `ValidatingAdmissionPolicy` (CEL, GA in Kubernetes 1.30+):

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: carton-approved-registries
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["mcp.kraftr.tech"]
        apiVersions: ["v1alpha1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["skills"]
  validations:
    - expression: "object.spec.versions.all(v, v.image.startsWith('ghcr.io/acme/skills/'))"
      message: "Skill images must come from ghcr.io/acme/skills/"
```

## SRE Triage Runbook

| Symptom | Diagnostic Commands & Telemetry | Root Cause & Remediation |
| :--- | :--- | :--- |
| **Skill missing from `skills/list`** | `kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=<skill>`<br>`kubectl get skillcatalog <cat> -n platform-skills -o jsonpath='{.status.boundSkills}'`<br>`kubectl logs -n platform-skills -l app.kubernetes.io/instance=<cat> \| grep 'skill loaded'` | Confirm the `SkillBinding` targets `<cat>`, check `SkillCatalog.status.boundSkills`, and verify `mount_name` -> `skill_name` mapping in startup logs (`frontmatter.name` defines the `skill://` URI authority, not `Skill.metadata.name`). |
| **`AwaitingValidation`** (binding) / `Progressing=AwaitingValidation` (catalog) | `kubectl get skill <skill> -n platform-skills -o jsonpath='{.status.versions}'`<br>`kubectl get jobs,pods -n platform-skills -l mcp.kraftr.tech/skill=<skill>`<br>`kubectl describe pod -n platform-skills -l mcp.kraftr.tech/skill=<skill>` | The version's validation `Job` has not finished. It usually takes seconds; a `Pending` entry whose message shows `ErrImagePull`/`ImagePullBackOff` means the image cannot be pulled with the `Skill`'s `imagePullSecrets` (catalog Secrets are not used for validation). After `300s` the version becomes `Invalid` (`ImagePullFailed`) and is retried every 10 minutes while it is bound. If the message shows `Unschedulable`, or no pod exists (`kubectl describe job` shows `FailedCreate`, typically a `ResourceQuota` or `LimitRange` rejecting the 50m/64Mi request, 500m/256Mi limit), the version becomes `Invalid` (`ValidationNotScheduled`) instead and is retried the same way. A `ValidationQueued` entry waits for one of the Skill's 3 running validation Jobs. A `Pending` entry with reason `MissingPullCredentials` creates no Job until the Skill's Secret is fixed. |
| **`InvalidSkill`** (binding and catalog `HEALTH`) | `kubectl get skill <skill> -n platform-skills -o jsonpath='{range .status.versions[*]}{.version} {.state} {.reason}: {.message}{"\n"}{end}'`<br>`kubectl get events -n platform-skills --field-selector involvedObject.kind=Skill` | The validation `Job` rejected the image (`InvalidSkill`: missing or malformed `SKILL.md` frontmatter, symlinks, non-regular files; `LimitExceeded`: > 512 files, > 16 MiB, depth or entry limits; `ValidationError`: validator failure; `ImagePullFailed`). The catalog never mounted it and keeps serving its other skills. Versions are immutable: publish a fixed version and move the `SkillBinding` to it. |
| **`NameCollision`** (binding and catalog `HEALTH`) | `kubectl get skillcatalog <cat> -n platform-skills -o jsonpath='{range .status.boundSkills[*]}{.name}@{.version} -> {.skillName}{"\n"}{end}'`<br>`kubectl describe skillbinding <name> -n platform-skills` | Two Skills bound to one catalog declare the same `SKILL.md` `frontmatter.name`. The earliest binding by `(creationTimestamp, name)` keeps serving; the later one is excluded before mounting and its message names the winner. Rename the skill in a new version, or bind it to another catalog. |
| **Quarantined skill at runtime / `RolloutStalled`** | `kubectl logs -n platform-skills -l app.kubernetes.io/instance=<cat> --tail=200 \| grep 'skill quarantined'`<br>Pod admin metrics: `carton_skills_quarantined{reason}` (`invalid_skill`, `limit_exceeded`, `name_collision`, `io_error`) and `/readyz` (`503`) | Defense in depth only: validation Jobs keep malformed and colliding skills out of pod specs, so this indicates a validator bug or a `carton-server` image newer than the one that validated the skill. The surge pod stays alive (no `startupProbe`) with `/readyz=503` while existing healthy replicas keep serving (`maxUnavailable: 0`). Unbind the offending `SkillBinding` and report the mismatch. |
| **`ImagePullBackOff` / `RolloutStalled`** | `kubectl describe pod -n platform-skills -l app.kubernetes.io/instance=<cat>`<br>`kubectl get events -n platform-skills --sort-by=.lastTimestamp` | Kubelet could not pull one or more digest-pinned `volumes[].image` entries. Verify the digest exists in the registry, node CRI supports KEP-4639 (`containerd >= 2.1` / `CRI-O >= 1.31`), and the registry's credentials are present in the same namespace, on the `Skill` (`spec.imagePullSecrets`, opted-in Secret) or the `SkillCatalog` (`spec.imagePullSecrets`). An existing but expired or under-privileged Secret passes the operator's credential gate and only fails here. |
| **`VersionConflict`** | `kubectl describe skillbinding <name> -n platform-skills`<br>`kubectl describe skillcatalog <cat> -n platform-skills` | Two `SkillBinding`s bind different versions of the same `Skill` to one catalog. `SkillBinding.status.catalogStatuses[].message` names the winning `sourceBinding` (earliest `(creationTimestamp, name)`). Align both bindings on one version or delete the losing binding. |
| **`MissingPullCredentials`** | `kubectl describe skillbinding <name> -n platform-skills`<br>`kubectl get skill <skill> -n platform-skills -o jsonpath='{.spec.imagePullSecrets}'`<br>`kubectl get secrets -n platform-skills -l mcp.kraftr.tech/skill-pull-secret=true` | The Skill declares `imagePullSecrets`, but none is an opted-in `kubernetes.io/dockerconfigjson` Secret with credentials for its registry. The binding message names each missing, unlabeled, mistyped, or malformed Secret. Create, label (`mcp.kraftr.tech/skill-pull-secret=true`), or fix the Secret; see [Private Skill Registries](#private-skill-registries). |
| **Request denied by `ValidatingAdmissionPolicy 'carton-…'`** | `kubectl get skillbindings -n <ns> --field-selector spec.skillRef.name=<skill>`<br>`kubectl get validatingadmissionpolicy <policy> -o yaml` | The request would break a reference: the message names the `SkillBinding`, `Skill` or `SkillCatalog` involved. Update or delete the referencing object first (for example move the binding to another version before pruning one, remove the Secret from the `Skill` before deleting it, unbind skills before lowering `maxSkills`). Upgrading several bindings of one `Skill` on a common catalog requires moving them all to one version: delete the duplicates first. Break-glass: set the policy binding's `validationActions` to `[Warn, Audit]`. |
| **`SkillNotFound` / `VersionNotFound` / `UnresolvedBindings`** | `kubectl describe skillbinding <name> -n platform-skills`<br>`kubectl get skill <skill> -n platform-skills -o yaml` | The referenced `Skill` CR or version does not exist. Bindings may be applied before their `Skill`; removing a referenced `Skill` or version is rejected at admission, so this otherwise comes from a race between two requests. Create the missing `Skill`/version or update/delete the referencing `SkillBinding`. |
| **`RetainedSkills`** (catalog `HEALTH`) / message `keeps serving <skill>@<version>` (binding) | `kubectl get skillcatalog <cat> -n platform-skills -o jsonpath='{range .status.boundSkills[?(@.retained)]}{.name}@{.version} {.retainedReason}{"\n"}{end}'`<br>`kubectl get deploy <cat> -n platform-skills -o jsonpath='{.metadata.annotations.mcp\.kraftr\.tech/served-skills}'` | The binding asks for a version that cannot be mounted (`retainedReason`: `MissingPullCredentials`, `InvalidSkill`, `NameCollision`, `VersionNotFound`, ...), so the catalog keeps serving the version it already mounted instead of dropping the skill. Fix the cause or move the binding to a valid version; delete the binding to stop serving the skill. While the new version is only `AwaitingValidation`, the catalog reports `PROGRESSING AwaitingValidation` instead. |
| **`SkillIdentityChanged`** (catalog `Warning` Event) | `kubectl get events -n platform-skills --field-selector reason=SkillIdentityChanged` | A `skill://<name>` URI is now served by another `Skill` (typically the binding that won a `NameCollision` was removed and the waiting binding took the name). Clients reading that URI now get different content: confirm the new owner is intended. |
| **`MaxSkillsExceeded`** | `kubectl get skillcatalog <cat> -n platform-skills -o jsonpath='{.spec.maxSkills} {.status.boundSkillCount}'`<br>`kubectl describe skillbinding <name> -n platform-skills` | Unique bound skills reached `SkillCatalog.spec.maxSkills` (default `25`, max `50`). Raise `spec.maxSkills` (up to `50`) or remove unused `SkillBinding`s. |

### Key Metrics (`:9090/metrics` on `carton-server`, `:8080/metrics` on `carton-operator`)

- `carton_skills_loaded`: number of healthy indexed skills in the pod catalog
- `carton_skills_quarantined{reason}`: quarantined directories grouped by bounded reason (`invalid_skill`, `limit_exceeded`, `name_collision`, `io_error`)
- `mcp_requests_total{mcp_method, jsonrpc_error_code}` & `mcp_request_duration_seconds{mcp_method}`: allowlisted protocol counters and latency histograms
- `mcp_tool_calls_total{tool, is_error}`: compatibility tool calls (`list_skills`, `get_skill`, `read_skill_file`, else `unknown`); tool errors are successful JSON-RPC calls, so they show up here rather than in `jsonrpc_error_code`
- `http_response_bytes`: wire response size histogram (`1 KiB`–`32 MiB`)
- Standard `controller-runtime` workqueue depth, reconcile duration, and error metrics on `carton-operator`

## Implementation Status

All four MVP v1 phases are implemented:

1. **Phase 1**: `kubebuilder init`, `mise.toml` / `Taskfile.yml` / `.golangci.yml`, and standalone `carton-server` (`internal/skills`, `internal/mcpserver`, `internal/httpserver`, `cmd/server`).
2. **Phase 2**: `Skill`, `SkillCatalog`, and `SkillBinding` CRD schemas (`api/v1alpha1/`), OpenAPI/CEL markers, DeepCopy codegen, CRD manifests, per-CRD RBAC roles, and `config/samples/`.
3. **Phase 3**: Deterministic resolver, `SkillCatalogReconciler`, `SkillBindingReconciler`, `cmd/operator`, Kustomize manifests, and `envtest` integration tests.
4. **Phase 4**: Multi-arch distroless Dockerfiles (`Dockerfile.operator`, `Dockerfile.server`), operations/RBAC/triage documentation, and end-to-end Kubernetes cluster verification.

## Documentation

- **Contributing Guide**: [CONTRIBUTING.md](CONTRIBUTING.md)
- **Local Testing with kind**: [docs/local-kind.md](docs/local-kind.md)
- **Architecture & Detailed Design**: [docs/designs/carton.md](docs/designs/carton.md)
- **Predecessor Ideation Brief**: [docs/designs/concepts_brief.md](docs/designs/concepts_brief.md)

## License

Copyright 2026 Kraftr. Licensed under the [Apache License, Version 2.0](LICENSE).
