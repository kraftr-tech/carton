# Carton: Kubernetes MCP Skills Server & Operator (SEP-2640)

*   **Author**: Cédric Moulard (`work@cedricmoulard.fr`)
*   **Status**: Proposed
*   **Date**: 2026-12-04

--------------------------------------------------------------------------------

## Overview

This document defines the MVP v1 design for **Carton**, a Kubernetes-native distribution system for AI coding agent skills implementing the Model Context Protocol (MCP) Skills Extension (**SEP-2640**, capability `io.modelcontextprotocol/skills`, Beta extension specification).

In SEP-2640, an **Agent Skill** is a directory containing a `SKILL.md` file (YAML frontmatter with `name` and `description`, followed by Markdown workflow instructions) and optional supporting text or binary files, up to 512 files and 16 MiB per skill, with SHA-256 digests per file. Clients discover skills via `skills/list` and `skills/get`, and read files on demand via `resources/read` using `skill://<name>/<relpath>` URIs whose URI authority (`<name>`) matches the `SKILL.md` frontmatter `name` with zero silent shadowing. `Skill.metadata.name` (the Kubernetes resource name and pod mount directory) and `SKILL.md` `frontmatter.name` (the MCP URI authority) are independent identifiers mapped in `carton-server` startup logs.

Carton consists of two Go deliverables:

1.  **A Kubernetes Operator (`mcp.kraftr.tech/v1alpha1`)** built with `controller-runtime` / Kubebuilder, managing three namespace-scoped Custom Resource Definitions (CRDs):
    *   **`Skill`**: Declares a logical skill and its published versions (`spec.versions[]`, keyed uniquely by `version`), where each version maps to one digest-pinned OCI image (`@sha256:...`, standard OCI image tar filesystem layers). Built-in CRD CEL validation prevents single-step in-place mutation of an existing version's digest. No skill file payloads are stored in etcd.
    *   **`SkillCatalog`**: Declares a domain-scoped MCP HTTP endpoint (`1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service` in v1) bounded by `maxSkills`. External exposure (`Ingress` or Gateway API `HTTPRoute`) is out of scope for the operator in MVP v1.
    *   **`SkillBinding`**: Modeled on Kubernetes `RoleBinding` (`1 skillRef.{name, version}` -> `N catalogRefs[]`, evaluated as an idempotent union). `skillRef.name` is immutable while `skillRef.version` is mutable, allowing governors to pin and upgrade skill versions per catalog via namespace-level Kubernetes RBAC.
2.  **A Common Compiled Go MCP Server Image (`carton-server`)**: A single Go binary shared across all `SkillCatalog` `Deployment`s. The operator mounts bound `Skill` version OCI images read-only into the pod using Kubernetes native OCI Image Volumes (`volumes[].image`, KEP-4639, Beta in Kubernetes 1.33 / GA in 1.36). The binary validates and indexes mounted directories once at startup, quarantines invalid or name-colliding skills (failing `/readyz` on any quarantine so broken rollouts halt before replacing healthy pods), and serves stateless MCP Streamable HTTP to clients such as Claude Code.

## The Problem

Without Kubernetes-native governance, organizations adopting AI coding agents (such as Claude Code) often distribute skills ad hoc by copying and editing folders on developer workstations. This creates three operational gaps:

1.  **No domain-scoped sharing**: Engineering domains (data, platform, security, backend) cannot publish a single authoritative set of workflows to their users without manual workstation syncing.
2.  **No role separation or exposure auditability**: Platform teams cannot separate who publishes a skill artifact from who authorizes its exposure to a catalog, nor can they query a single source of truth to answer "where is this skill (and which version) currently exposed?"
3.  **Silent cross-catalog breakage without version pinning**: Sharing a single mutable skill image across multiple catalogs pushes breaking instruction changes to every consuming domain at once, with no way for one domain to pin `1.0.0` while another adopts `1.1.0`.

Moving skill governance into Kubernetes introduces two additional architectural constraints that Carton must address:

1.  **Control-plane storage limits**: Storing SEP-2640 skill bundles (up to 16 MiB and 512 text or binary files) inline in CRDs or `ConfigMap`s hits etcd's ~1.5 MiB object ceiling and 2 GiB default quota, bloating watch caches and risking torn reads.
2.  **Security and token-budget drift with implicit selectors**: Wiring skills to catalogs via label selectors lets anyone with write access on `Skill` labels inject untrusted content into matching catalogs and expand `skills/list` without bound—inflating LLM input token usage on every turn.

## Goals

*   **Stateless SEP-2640 Protocol Compliance**: Implement `io.modelcontextprotocol/skills` over stateless MCP Streamable HTTP (`skills/list` with cursor pagination, `skills/get`, and `resources/read` over `skill://<name>/<relpath>` URIs), supporting up to 512 files and 16 MiB per skill, per-file SHA-256 digests, and zero silent shadowing (waiving stateful `-32021` session-capability checks in stateless mode).
*   **Three-CRD Multi-Version Governance (`mcp.kraftr.tech/v1alpha1`)**: Provide a Go operator managing `Skill`, `SkillCatalog`, and `SkillBinding` within a namespace, keeping skill file payloads out of etcd and reconciling each `SkillCatalog` to a `Deployment` + `ClusterIP` `Service` backed by Kubernetes native OCI Image Volumes.
*   **RBAC Separation, Version Pinning & Exposure Auditability**: Support 1:N `SkillBinding` (`1 skillRef` -> `N catalogRefs[]`), native `kubectl --field-selector` auditing via CRD `selectableFields`, pre-mount `VersionConflict` detection, and resolved catalog status reporting.
*   **Unified Go Runtime & Fault-Isolated Rollouts**: Run one operator-managed Go MCP server image across all `SkillCatalog` Deployments, pre-indexing skills at startup, enforcing `maxSkills`, bounded HTTP and large-file read concurrency, `Origin` CSRF protection, strict `/readyz` rollout gating, and bounded-cardinality Prometheus telemetry.
*   **Forward-Compatible Schema Boundaries**: Structure `v1alpha1` CRDs and standard `net/http` middleware to reserve additive extension points for post-v1 admission webhooks, external ingress, endpoint authentication/authorization, `ClusterSkill`, and shared multi-tenant gateways.
*   **End-to-End MVP Verification**: Deploy a `SkillCatalog` and bound versioned `Skill` in a Kubernetes cluster, connect Claude Code over HTTP via `kubectl port-forward`, and verify discovery and invocation.

## Non-Goals

The following capabilities are out of scope for MVP v1:

*   **Kubernetes Admission Validation Webhooks**: Validating admission webhooks are deferred to post-v1. Referential integrity (deleting a referenced `Skill`, version or pull Secret; conflicting or over-capacity bindings) is enforced with `ValidatingAdmissionPolicy` instead (see [Lifecycle Events & Serving Continuity](#e-lifecycle-events--serving-continuity)). Skill content is instead validated asynchronously before it is mounted (see [Pre-Mount Skill Validation](#d-pre-mount-skill-validation)); content scanning beyond SEP-2640 rules (malware, secrets, policy linting) stays out of scope.
*   **External Network Exposure Management**: Provisioning `Ingress`, `LoadBalancer`, `NetworkPolicy`, or Gateway API `HTTPRoute` resources is out of scope for the operator; it creates only a `ClusterIP` `Service` per `SkillCatalog`.
*   **Skill Authoring & Build Pipelines**: Authoring tools, CI workflows that build or sign OCI skill images, and upstream Git source management are permanently out of scope; Carton handles distribution only.
*   **MCP Endpoint Authentication & Authorization**: MCP Streamable HTTP endpoints are unauthenticated cluster-internal `ClusterIP` Services in v1; AuthN/AuthZ is deferred to v2.
*   **Cross-Namespace Bindings (`ClusterSkill`)**: `SkillBinding` is restricted to `Skill` and `SkillCatalog` objects in the same namespace in v1.
*   **OpenTelemetry Distributed Tracing**: Exported OTLP tracing is deferred to post-v1; MVP v1 relies on bounded-cardinality Prometheus metrics and structured JSON logs.
*   **Server-Side Skill Execution**: Skills are distributed strictly as read-only MCP resources; the server never executes scripts or tools bundled inside a skill.

## Open Questions

None. Lifecycle decisions are recorded in [Lifecycle Events & Serving Continuity](#e-lifecycle-events--serving-continuity).

## Critical User Journeys (CUJs)

### CUJ 1: Publish a Versioned Skill, Bind It to a Domain Catalog, and Use It in Claude Code

*   **Given**: A Kubernetes cluster (v1.33+ with `ImageVolume` enabled and compatible CRI, or v1.36+ GA) running `carton-operator` in dedicated namespace `carton-system`, a workload namespace `platform-skills`, an OCI registry hosting a valid skill image (standard OCI image tar filesystem layers, e.g., `FROM scratch`, placing `SKILL.md` at `/` with files readable by UID/GID `65532`, <= 16 MiB / 512 files), and a developer workstation running Claude Code with SEP-2640 support.
*   **When**: A skill publisher creates a `Skill` CR (`mcp.kraftr.tech/v1alpha1`) in `platform-skills` with `spec.versions[{version: "1.0.0", image: "<repo>@sha256:..."}]`; a platform engineer creates a `SkillCatalog` CR (`data-engineering`) in `platform-skills`; a domain governor creates a `SkillBinding` CR binding `(sql-review, 1.0.0)` to `data-engineering`; and for local dev/smoke testing, the developer reaches the `data-engineering` `ClusterIP` `Service` via `kubectl port-forward` from Claude Code.
*   **Then**: The operator reconciles `data-engineering` into a `Deployment` and `ClusterIP` `Service` in `platform-skills`, mounting the `1.0.0` OCI Image Volume read-only at `/skills/sql-review` (keyed by `Skill.metadata.name`) with `IfNotPresent`; `carton-server` indexes the skill, computes SHA-256 digests, and maps `mount_name` to `SKILL.md` `frontmatter.name` in startup logs; `SkillCatalog.status` and `SkillBinding.status` report `Ready`/`Bound`; and Claude Code discovers the skill via `skills/list`, fetches its files via `skills/get` and `resources/read` over `skill://<frontmatter.name>/...` URIs, and executes the skill workflow.

### CUJ 2: Share One Skill Across Domains at Different Versions and Audit Exposure by Version

*   **Given**: `Skill/sql-review` declares versions `1.0.0` and `1.1.0`, and two `SkillCatalog` CRs (`data-engineering` and `analytics`) exist in the same namespace.
*   **When**: Governance binds `(sql-review, 1.0.0)` to `data-engineering` (including an accidental duplicate binding to the same version) and `(sql-review, 1.1.0)` to `analytics` via separate `SkillBinding` objects, and an auditor runs `kubectl get skillbindings --field-selector spec.skillRef.name=sql-review` and `--field-selector spec.skillRef.name=sql-review,spec.skillRef.version=1.0.0`.
*   **Then**: `data-engineering` mounts `1.0.0` once (duplicate bindings are deduplicated idempotently) while `analytics` mounts `1.1.0` with no unintended cross-catalog rollout; `kubectl` returns all bindings for `sql-review` or only those pinned to `1.0.0` natively via `selectableFields`; and each `SkillCatalog.status` lists `sql-review` with its bound `version`, OCI image digest, and `sourceBinding`.

### CUJ 3: Prevent In-Place Version Overwrites and Opt In to a New Version

*   **Given**: Claude Code clients are actively connected to a multi-replica `SkillCatalog` (`data-engineering`) pinned to `(sql-review, 1.0.0)`.
*   **When**: (a) The skill publisher tries to overwrite `1.0.0`'s `image` digest in place in a single update; (b) the publisher instead appends `{version: "1.1.0", image: "<repo>@sha256:bbb..."}` to `Skill/sql-review`; and (c) the domain governor updates `SkillBinding.spec.skillRef.version` from `1.0.0` to `1.1.0` (while `skillRef.name` remains immutable).
*   **Then**: Step (a) is rejected by the Kubernetes API server via CRD CEL validation; step (b) succeeds with zero rollout on `data-engineering`; and step (c) updates the `volumes[].image` reference on `data-engineering` and triggers a rolling update (`maxUnavailable: 0, maxSurge: 1`) without per-replica `Mcp-Session-Id` session-affinity errors when routed via an in-cluster `Service`/`Ingress`/`HTTPRoute`, serving `1.1.0` once the rollout completes (see [Security & Privacy](#security--privacy) for `kubectl port-forward` tunnel behavior and [Risks & Limits](#risks--limits) for the rolling-update mixed-version window).

### CUJ 4: Handle Version Removal, Version Conflicts, Catalog Overflow, and Startup Quarantine

*   **Given**: A `SkillCatalog` with `maxSkills: 25` is serving healthy skills, including `(sql-review, 1.0.0)`.
*   **When**:
    *   (a) A new `SkillBinding` pushes the unique bound skill count above 25.
    *   (b) A second `SkillBinding` attempts to bind `(sql-review, 1.1.0)` to the same `SkillCatalog` that already binds `1.0.0`.
    *   (c) The publisher removes `1.0.0` from `Skill/sql-review`'s `spec.versions[]` while a binding still references it.
    *   (d) A bound `Skill` OCI image is malformed (missing/invalid `SKILL.md` frontmatter, > 512 files, > 16 MiB, or excessive directory depth or entry count).
    *   (e) Two distinct `Skill` CRs bound to the same `SkillCatalog` contain OCI images declaring the same `SKILL.md` frontmatter `name`.
*   **Then**:
    *   For (a), (b) and (c), the API server rejects the request through the `carton-binding-capacity`, `carton-binding-version-conflict` and `carton-skill-version-in-use` admission policies, with a message naming the conflicting object. The rules below apply when two concurrent requests bypass those checks.
    *   On overflow (a), the operator refuses to exceed `maxSkills` (selecting up to 25 skills deterministically by `(binding.creationTimestamp, binding.metadata.name)`) and marks `MaxSkillsExceeded` on `SkillCatalog.status` and the affected `SkillBinding.status` target.
    *   On a same-`Skill` version conflict (b), the operator resolves deterministically by `(binding.creationTimestamp, binding.metadata.name)` and marks the losing binding `VersionConflict` (naming the winning `sourceBinding`) before touching the `Deployment`.
    *   On removal of a bound version (c), the operator marks the referencing `SkillBinding` target `VersionNotFound`, marks `SkillCatalog.status` `Degraded=True` (`UnresolvedBindings`), emits a `Warning` Event, and keeps serving the last mounted version (see [Lifecycle Events & Serving Continuity](#e-lifecycle-events--serving-continuity)).
    *   On a malformed skill (d), the operator's validation `Job` for that `(Skill, version)` reports it `Invalid` on `Skill.status.versions[]` before any catalog mounts it; referencing bindings report `InvalidSkill` with the rule violated, the catalog marks `Degraded=True` (`InvalidSkill`), and its `Deployment` is not touched.
    *   On a frontmatter `name` collision (e), the catalog resolver, which knows every validated version's `frontmatter.name`, keeps the first-ordered binding by `(binding.creationTimestamp, binding.metadata.name)` and excludes the later one before mounting: the later binding reports `NameCollision` naming the winner, the catalog marks `Degraded=True` (`NameCollision`), and the skill already served keeps being served.
    *   As a defense in depth, if a malformed or colliding skill still reaches a pod (for example a validator bug), `carton-server` quarantines the invalid skill or **both** colliding skills, sets `carton_skills_quarantined{reason}`, logs structured error details naming every quarantined mount directory and rule violated, and returns `503` on `/readyz`—halting the `maxUnavailable: 0` rollout on the surge pod while keeping existing healthy replicas serving and surfacing `RolloutStalled` on `SkillCatalog.status`.

## Technical Plan (Architecture)

The system (**Carton**, `github.com/kraftr-tech/carton`) is structured as a single Go module producing two container images: the **Kubernetes operator** (`cmd/operator` -> `carton-operator`) scaffolded with **Kubebuilder** (`controller-runtime` + `controller-gen`), and the **common MCP skills server** (`cmd/server` -> `carton-server`) built on `github.com/modelcontextprotocol/go-sdk`. Core SEP-2640 indexing, validation, and protocol logic lives in Kubernetes-agnostic Go packages (`internal/skills` and `internal/mcpserver`) so protocol compliance can be unit-tested and conformance-tested without a cluster.

### 1. High-Level Architecture

```text
  [Skill Publisher]        [Domain Governor]         [Platform Engineer]
         |                         |                          |
  Skill CR (versions[])     SkillBinding CR            SkillCatalog CR
  (digest-pinned)         (skillRef.name+version)             |
         \                         |                         /
          +------------------------+------------------------+
                                   |
                                   v
                   +-------------------------------+
                   |     Kubernetes API Server     |
                   |  (mcp.kraftr.tech/v1alpha1)   |
                   |  OpenAPI @sha256 + CEL rules  |
                   |  selectableFields: name,ver   |
                   +---------------+---------------+
                                   | Watch / Informers
                                   v
                   +-------------------------------+
                   |    carton-operator (Go)       |
                   |  - SkillReconciler            |--------------+
                   |  - SkillCatalogReconciler     |              | 1 Job per bound
                   |  - SkillBindingReconciler     |              | (Skill, version)
                   +---------------+---------------+              v
                                   |                  +-----------------------+
                                   |                  | Validation Job        |
                                   |                  |  carton-server        |
                                   |                  |   validate (1 skill)  |
                                   |                  |  -> Skill.status      |
                                   |                  +-----------------------+
                                   | Reconciles validated skills only (OwnerReferences)
               +-------------------+-------------------+
               v                                       v
  +-------------------------+             +-------------------------+
  | Deployment (1 per Cat.) |             | ClusterIP Service :8080 |
  |  Pod: carton-server(Go) |<------------|   POST /mcp (Stateless) |
  |   - :8080 MCP HTTP      |             +------------+------------+
  |   - :9090 Admin/Metrics |                          ^
  |   - RO OCI Volumes:     |                          | kubectl port-forward
  |     /skills/<cr-name-1> |                          | (or external routing)
  |     /skills/<cr-name-2> |                +---------+---------+
  +------------+------------+                |    Claude Code    |
               | Kubelet / containerd        | (SEP-2640 Client) |
               v                             +-------------------+
       +---------------+
       | OCI Registry  |
       | (1 Ver = 1Img)|
       +---------------+
```

### 2. Custom Resource Definitions (`mcp.kraftr.tech/v1alpha1`)

All three CRDs are namespace-scoped in MVP v1 and rely on built-in Kubernetes CRD OpenAPI v3 schemas and CEL validation, plus `ValidatingAdmissionPolicy` objects for cross-object rules (no validating admission webhooks).

#### A. `Skill`

Stores metadata and a bounded map-list of version-to-OCI-image mappings (bounded under 64 KiB by `maxItems` and string length limits; zero file payloads in etcd). Schema and transition checks execute synchronously in the Kubernetes API server; content checks run asynchronously in operator-managed validation `Job`s whose results are recorded in `.status.versions[]` (see [Pre-Mount Skill Validation](#d-pre-mount-skill-validation)).

```yaml
apiVersion: mcp.kraftr.tech/v1alpha1
kind: Skill
metadata:
  name: sql-review
  namespace: platform-skills
spec:
  versions:
    - version: 1.0.0
      image: ghcr.io/acme/skills/sql-review@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08
    - version: 1.1.0
      image: ghcr.io/acme/skills/sql-review@sha256:4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a
  imagePullSecrets:             # Optional: credentials for this Skill's registry
    - name: ghcr-acme-skills    # dockerconfigjson Secret labeled mcp.kraftr.tech/skill-pull-secret=true
status:
  validated: 1/2                # Validated versions / spec versions
  versions:                     # One entry per spec version, validated as soon as it is declared
    - version: 1.0.0
      image: ghcr.io/acme/skills/sql-review@sha256:9f86...   # digest the result applies to
      state: Validated          # Pending | Validated | Invalid
      skillName: sql-review     # SKILL.md frontmatter.name (MCP URI authority)
      validator: ghcr.io/kraftr-tech/carton-server@sha256:...  # server image that validated it
      lastValidated: "2026-12-06T17:00:00Z"
    - version: 1.1.0
      image: ghcr.io/acme/skills/sql-review@sha256:4b22...
      state: Invalid
      reason: InvalidSkill      # InvalidSkill | LimitExceeded | ImagePullFailed | ValidationNotScheduled | ValidationError
      message: 'SKILL.md frontmatter: name "SQL Review" does not match ^[a-z0-9]+(-[a-z0-9]+)*$'
      validator: ghcr.io/kraftr-tech/carton-server@sha256:...
      lastValidated: "2026-12-06T17:01:00Z"
```

*   **OpenAPI & CEL Guarantees Without Webhooks**:
    *   `versions` is a map-keyed list (`version` unique, 1 to 50 items) with constrained version characters (compatible with `--field-selector`) and OpenAPI digest validation enforcing `@sha256:<64 hex>` (disallowing mutable tags and whitespace).
    *   A CRD CEL transition rule forbids changing `image` for an existing `version` key in a single update. Publishers can prune unreferenced versions; removing a version still referenced by a `SkillBinding` is rejected by the `carton-skill-version-in-use` admission policy (see [Lifecycle Events & Serving Continuity](#e-lifecycle-events--serving-continuity), and [Risks & Limits](#risks--limits) for the remove-then-re-add caveat on unreferenced versions).
    *   Because all images are digest-pinned, the operator always configures `pullPolicy: IfNotPresent` on generated OCI Image Volumes; `Skill` exposes no mutable `imagePullPolicy` field.
*   **Registry Credentials Follow the Skill**: The registry is a property of the published `Skill`, not of the catalog serving it, so `Skill.spec.imagePullSecrets` (max `8`) names the `kubernetes.io/dockerconfigjson` Secrets that cover its images. See [Skill Registry Credentials](#skill-registry-credentials).
*   **Unidirectional State**: `Skill` never tracks referencing `SkillCatalog` or `SkillBinding` objects, avoiding bidirectional write contention. `status.versions[]` only records facts about each version's image (validation outcome and `frontmatter.name`), which are independent of where the version is bound.
*   **`kubectl` Printer Columns**: `VALIDATED` (validated versions over versions recorded in status, for example `1/2`), `AGE`.

#### B. `SkillCatalog`

Declares one domain-scoped MCP HTTP serving endpoint (`1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service`). Root-level CRD CEL validation enforces RFC 1035 DNS label syntax (`<= 63` chars, lowercase alphanumeric and hyphens starting with `[a-z]`) on `metadata.name` so generated `Service` names and selector labels are always valid.

```yaml
apiVersion: mcp.kraftr.tech/v1alpha1
kind: SkillCatalog
metadata:
  name: data-engineering
  namespace: platform-skills
spec:
  replicas: 2                   # Default: 1; minimum: 0 (ScaledToZero when 0)
  maxSkills: 25                 # Default: 25; range: 1..50
  imagePullSecrets:             # Optional pull secrets for private OCI registries
    - name: ghcr-creds
  server:                       # Bounded workload overrides (image and log level stay operator-controlled)
    resources: {}               # Optional ResourceRequirements (operator-defined CPU/memory defaults when omitted)
status:
  observedGeneration: 1
  endpoint: http://data-engineering.platform-skills.svc.cluster.local:8080/mcp
  readyReplicas: 2
  boundSkillCount: 1
  boundSkills:
    - name: sql-review
      version: 1.0.0
      sourceBinding: sql-review-exposure
      imageReference: ghcr.io/acme/skills/sql-review@sha256:9f86...
      mountPath: /skills/sql-review
      skillName: sql-review     # frontmatter.name, used to detect name collisions
  conditions:
    - type: Ready
      status: "True"
      reason: Available
    - type: Progressing
      status: "False"
      reason: Complete
    - type: Degraded
      status: "False"
      reason: Nominal
```

*   **Bounded Spec Surface**: `SkillCatalog.spec` keeps MCP catalog semantics separate from Kubernetes Deployment fields and prevents catalog editors from executing arbitrary container images by keeping the server image and log level strictly on operator flags—exposing only `replicas`, `maxSkills`, `imagePullSecrets`, and optional `server.resources`.
*   **`kubectl` Printer Columns**: `ENDPOINT`, `BOUND`, `READY`, `PROGRESSING` (`Progressing` reason), `HEALTH` (`Degraded` reason: `Nominal` when healthy, otherwise the highest-precedence issue), `AGE`. `BOUND` counts the desired mount projection, so it changes as soon as a binding is edited; `PROGRESSING` tells whether pods already serve it.

#### C. `SkillBinding`

Modeled on Kubernetes `RoleBinding` (`1 skillRef.{name, version}` -> `N catalogRefs[]`), evaluated as an additive idempotent union within the namespace.

```yaml
apiVersion: mcp.kraftr.tech/v1alpha1
kind: SkillBinding
metadata:
  name: sql-review-exposure
  namespace: platform-skills
spec:
  skillRef:                     # skillRef.name immutable via CEL; skillRef.version mutable
    name: sql-review
    version: 1.0.0
  catalogRefs:                  # Map-keyed by name (1..50 unique targets)
    - name: data-engineering
    - name: analytics
status:
  observedGeneration: 1
  boundTargets: "1/2"
  conditions:
    - type: Ready
      status: "False"
      reason: PartialBinding
  catalogStatuses:
    - name: data-engineering
      state: Bound              # Bound | Pending | SkillNotFound | VersionNotFound | MissingPullCredentials | AwaitingValidation | InvalidSkill | CatalogNotFound | VersionConflict | NameCollision | MaxSkillsExceeded
      reason: Mounted
      message: "Mounted sql-review@1.0.0 in Deployment data-engineering at /skills/sql-review"
    - name: analytics
      state: VersionConflict
      reason: ConflictingVersionBound
      message: "Catalog analytics already binds sql-review@1.1.0 via SkillBinding sql-review-analytics"
```

*   **CRD `selectableFields` (Kubernetes 1.32+ GA)**: `SkillBinding` declares selectable fields on `.spec.skillRef.name` and `.spec.skillRef.version`, enabling native `kubectl get skillbindings --field-selector` exposure audits.
*   **Partial Immutability Without Webhooks**: CRD CEL validation keeps `spec.skillRef.name` immutable while allowing governors to update `spec.skillRef.version` in place without deleting and recreating the binding.
*   **`kubectl` Printer Columns**: `SKILL`, `VERSION`, `TARGETS` (backed by `status.boundTargets`), `READY`, `AGE`.

### 3. Operator Reconciliation & Workload Contract

The Go operator runs **two** reconcilers under a single `controller-runtime` Manager (with optional leader election for HA), using label-filtered informer caches (`app.kubernetes.io/managed-by: carton-operator`) for `Deployment` and `Service` so unrelated cluster workloads are never cached:

#### A. `SkillCatalogReconciler` (Single Resolution & Workload Authority)

*   **Watches**: Watches `SkillCatalog` (primary), owned `Deployment` and `Service`, plus namespace-scoped `SkillBinding` (enqueuing the union of old and new `catalogRefs` on update so removed catalogs reconcile immediately) and `Skill` objects (ignoring status-only updates on `SkillBinding`/`Skill`), listing namespace bindings directly from the in-memory `controller-runtime` informer cache.
*   **Stateless Spec Resolution**: Collects all namespace `SkillBinding`s targeting the `SkillCatalog` and processes them in deterministic `(binding.creationTimestamp, binding.metadata.name)` order. It never reads `SkillCatalog` or `SkillBinding` status back into resolution; the only status it consumes is `Skill.status.versions[]`, a fact about immutable images rather than about past resolutions:
    1.  Skips bindings whose `Skill` or `skillRef.version` is missing (`SkillNotFound` / `VersionNotFound`), recording them so `SkillCatalog.status` reports `Degraded=True` (`Reason: UnresolvedBindings`, lowest precedence after `MaxSkillsExceeded`) and emits a `Warning` Event.
    2.  Deduplicates identical `(skillRef.name, skillRef.version)` pairs idempotently, recording the earliest winning `sourceBinding` name.
    3.  **Pre-Mount `VersionConflict` Detection**: Retains the first-ordered version for a `skillRef.name`, ignores conflicting later versions, marks `Degraded=True` (`Reason: VersionConflict`), and emits a `Warning` Event.
    4.  **Validation Gate**: Skips a binding whose `(Skill, version)` is not `Validated` for the version's current image digest: `Pending` (validation `Job` not finished) is reported as `AwaitingValidation` and `Invalid` as `InvalidSkill` (`Degraded=True`, `Reason: InvalidSkill`). A gated binding neither claims the Skill name, nor a `frontmatter.name`, nor a `maxSkills` slot. A version validated by an older validator stays mountable while it is revalidated, so operator upgrades never unmount healthy skills.
    5.  **Pre-Mount `NameCollision` Detection**: Retains the first-ordered binding for each validated `frontmatter.name` (`skillName`) and excludes a later binding of a *different* `Skill` declaring the same name, marking `Degraded=True` (`Reason: NameCollision`) and emitting a `Warning` Event. Two versions of the same `Skill` are already handled by `VersionConflict`.
    6.  **Pull Credential Gate**: Before conflict and capacity checks, skips a binding whose `Skill` declares `imagePullSecrets` that do not cover the selected version's registry (see [Skill Registry Credentials](#skill-registry-credentials)), marking `Degraded=True` (`Reason: MissingPullCredentials`). A gated binding neither claims the Skill name nor consumes a `maxSkills` slot.
    7.  **Deterministic `maxSkills` Cap**: Stops accepting distinct skills once `SkillCatalog.spec.maxSkills` is reached, marking `Degraded=True` (`Reason: MaxSkillsExceeded`) and emitting a `Warning` Event.
*   **Deterministic Volume Injection**: Sorts accepted skills lexicographically by `Skill.metadata.name` before building `Deployment` volumes and mounts to prevent spurious PodSpec diffs. Each accepted `(skill, version)` maps to a collision-free 63-char DNS-1123 label volume name, a read-only OCI Image Volume with `IfNotPresent`, and container mount `/skills/<skill.Name>`.
*   **Rollout Safety & Status Conditions**:
    *   The reconciled `Deployment` uses `maxUnavailable: 0, maxSurge: 1` with `progressDeadlineSeconds: 120` so an unpullable image or a surge pod quarantined despite pre-mount validation does not terminate existing healthy replicas and surfaces `ProgressDeadlineExceeded` within 2 minutes.
    *   `Ready` reports `True` (`Available`) only when `desired > 0`, Deployment `observedGeneration` matches `generation`, `updatedReplicas == desired`, and `readyReplicas >= desired`; `replicas: 0` reports `Ready=True` (`ScaledToZero`); otherwise `Ready=False` (`Progressing`).
    *   `Progressing` mirrors the Deployment rollout so an in-flight rollout is distinguishable from a settled one during the `progressDeadlineSeconds` window, before `RolloutStalled` is reported: `False` (`RolloutStalled`) when the Deployment reports `Progressing=False/ProgressDeadlineExceeded`; `True` (`RolloutInProgress`) while Deployment `observedGeneration < generation` or old/unavailable replicas remain; otherwise `True` (`AwaitingValidation`) while a binding targeting the catalog waits for its validation `Job`, else `False` (`Complete`, including `replicas: 0`).
    *   `Degraded` uses deterministic precedence (`RolloutStalled` > `InvalidSkill` > `NameCollision` > `VersionConflict` > `MaxSkillsExceeded` > `UnresolvedBindings` > `MissingPullCredentials` > `RetainedSkills`) with an aggregated message; otherwise `False` (`Nominal`).
*   **Pod Pull Secrets**: The pod's `imagePullSecrets` are `SkillCatalog.spec.imagePullSecrets` in declared order followed by the sorted, de-duplicated `Skill.spec.imagePullSecrets` of every accepted skill.
*   **Ownership & Deletion Safety**: Sets controller `OwnerReference` and `app.kubernetes.io/managed-by: carton-operator` on the generated `Deployment` and `ClusterIP` `Service` (port `8080` only—admin port `9090` is never added to the `Service`). No custom finalizers are used in v1, avoiding operator finalizer deadlocks on uninstall or rollback.
*   **Control-Plane vs. Runtime Quarantine Boundary**: Skill content is checked before mounting by validation `Job`s ([Pre-Mount Skill Validation](#d-pre-mount-skill-validation)), so `SkillCatalog.status.boundSkills` and `SkillBinding` `Bound` only list validated, non-colliding skills. `carton-server` still validates its mounts at startup as a defense in depth: an unexpected runtime quarantine fails `/readyz` on the surge pod, halts the rollout and surfaces as `RolloutStalled`, with details in pod startup logs and Prometheus gauges. The operator never contacts catalog pods over the network, and `carton-server` pods keep `automountServiceAccountToken: false`.

#### B. `SkillBindingReconciler` (Governance Status Projection)

*   **Watches**: Watches `SkillBinding`, `Skill` (spec changes only), and `SkillCatalog` (Create/Delete plus updates changing `spec.maxSkills`, `status.boundSkills` or `status.boundSkillCount`, ignoring `readyReplicas`-only ticks), plus `Skill` status changes to `status.versions[]`, in the namespace, without re-running catalog resolution.
*   **Per-Target Projection**: For each target in `spec.catalogRefs`, evaluates in order:
    1.  `Skill` missing -> `SkillNotFound`.
    2.  `skillRef.version` absent from `Skill.spec.versions` -> `VersionNotFound`.
    3.  `Skill.spec.imagePullSecrets` set but none covers the version's registry -> `MissingPullCredentials`.
    4.  `Skill.status.versions[]` has no `Validated` entry for the version's current digest -> `AwaitingValidation` (`Pending` or missing entry) or `InvalidSkill` (`Invalid`, with the validator's reason and message).
    5.  `SkillCatalog` missing -> `CatalogNotFound`.
    6.  `SkillCatalog.status.boundSkills` matches `name` and `version` -> `Bound`.
    7.  `SkillCatalog.status.boundSkills` has an entry for a *different* `Skill` with the same `skillName` as this version -> `NameCollision` citing that `Skill` and its `sourceBinding`.
    8.  `SkillCatalog.status.boundSkills` matches `name` at a different `version` with `sourceBinding != binding.Name` -> `VersionConflict` citing `sourceBinding`; if `sourceBinding == binding.Name`, -> `Pending` (avoids transient self-conflict during CUJ 3 in-place upgrades).
    9.  `SkillCatalog.status.boundSkillCount >= maxSkills` without `name` -> `MaxSkillsExceeded`.
    10. Otherwise -> `Pending` until `SkillCatalogReconciler` converges.
*   **Status & Events**: Updates `status.boundTargets`, aggregate `Ready` condition, and emits `events.k8s.io/v1` Events when a target's state, reason, or message changes (suppressing `Pending`).

#### C. Skill Registry Credentials

Kubelet pulls skill images (OCI Image Volumes) with the pod's `imagePullSecrets`; neither the operator nor `carton-server` contacts a registry. Credentials therefore must reach the pod spec, and the design question is who declares them.

*   **Problem with catalog-only credentials**: With credentials only on `SkillCatalog.spec.imagePullSecrets`, a catalog must hold credentials for every registry any future `SkillBinding` may bind to it, although the registry is chosen by the `Skill` publisher. An uncovered binding is only discovered as `ImagePullBackOff`, attributed to the Deployment rather than to the binding, and the `maxUnavailable: 0` rollout then blocks every later change to that catalog.
*   **Decision**: Credentials follow the `Skill`:
    1.  `Skill.spec.imagePullSecrets` names `kubernetes.io/dockerconfigjson` Secrets in the same namespace. The pod receives the catalog's Secrets followed by the Secrets of every accepted Skill. `SkillCatalog.spec.imagePullSecrets` remains for the server image and for credentials shared by a whole catalog.
    2.  **Opt-in label (confused-deputy guard)**: A Secret is honored only when labeled `mcp.kraftr.tech/skill-pull-secret=true`. Without it, a `Skill` publisher who cannot read a namespace Secret could still make kubelet use it to pull a private image and then read that image's files over MCP. Labeling requires `update` on Secrets, which the Skill publisher persona does not hold. The operator's Secret informer is restricted to this label.
    3.  **Pre-mount credential gate**: When a `Skill` declares `imagePullSecrets`, the operator parses them and requires at least one auths key to match the selected version's registry, following kubelet matching rules (scheme ignored, `*` matches one DNS label, port must match, key path must prefix the repository path, Docker Hub aliases normalized). Otherwise the binding is excluded from the pod, reported as `MissingPullCredentials` on the `SkillBinding` and as `Degraded=True` on the catalog, and the rest of the catalog keeps rolling out. Secret changes re-trigger reconciliation.
*   **Accepted limits**:
    *   A `Skill` without `imagePullSecrets` is not checked: its image may be public or covered by catalog- or node-level credentials (kubelet credential providers, workload identity), which the operator cannot observe. Such a Skill can still stall a rollout with `ImagePullBackOff`.
    *   The gate checks that a credential *exists* for the registry, not that it is valid: an expired token or missing repository permission still fails at pull time.
    *   The operator gains cluster-wide `get/list/watch` on Secrets (only labeled Secrets are cached).
    *   Pod pull secrets are pod-wide: a Skill's Secret is also available to kubelet when pulling other images of the same pod. Restricting which registries a Skill may reference stays the job of a `ValidatingAdmissionPolicy` (see [Production Exposure & Hardening](../../README.md#production-exposure--hardening)).
*   **Alternatives considered**: Node-level credentials only (removes the coupling but only for clusters whose nodes the platform team controls); a per-version Secret list (more precise, but versions of one Skill normally share a registry); an operator-wide Secret allowlist flag (coarser than a per-Secret label and requires operator redeploys).

#### D. Pre-Mount Skill Validation

`carton-server` validates mounted skills at startup and quarantines malformed or colliding ones, but that check runs only once a skill is already in the catalog's pod spec. A bad binding then stalls the `maxUnavailable: 0` rollout (`RolloutStalled`), every later change to that catalog queues behind it, and the error is attributed to the `Deployment` rather than to the binding that caused it. Validation therefore moves before mounting, split by what each check depends on.

*   **Per-image checks run once per `(Skill, version)`**: Image pullability, `SKILL.md` presence and frontmatter, SEP-2640 file, size, depth and entry limits, symlinks and non-regular files depend only on the image. Because a version's `image` is digest-pinned and immutable (CEL), the outcome is a permanent fact about that digest and is recorded on `Skill.status.versions[]`, not on bindings: ten bindings of the same version trigger one validation.
*   **Cross-skill checks run in the catalog resolver**: A `frontmatter.name` collision depends on which skills are bound together, so no per-image check can detect it. The validation records each version's `frontmatter.name` (`skillName`), and `ResolveForCatalog` excludes later colliding bindings before mounting (step 5 of [Stateless Spec Resolution](#a-skillcatalogreconciler-single-resolution--workload-authority)), exactly like `VersionConflict`.
*   **`SkillReconciler` and validation `Job`s**:
    1.  A new `SkillReconciler` watches `Skill`, `SkillBinding` (to learn which versions are referenced), its own `Job`s and their pods (by the `mcp.kraftr.tech/skill` label), and opted-in pull `Secret`s. It validates every version as soon as it is declared, so a publisher learns that a version is broken (malformed content, mistyped digest) before anyone binds it, and binding an already validated version mounts it without waiting. At most 3 validation `Job`s run at once per `Skill`, versions referenced by a `SkillBinding` first; the others wait as `Pending` (`ValidationQueued`). Status entries of versions removed from `spec` are dropped.
    2.  A version needs validation when it has no status entry or its entry is `Pending`, or when its entry's `image` differs from the spec digest (remove-then-re-add). Revalidation is limited to versions referenced by a `SkillBinding`, so an operator upgrade does not start a Job for every published version: a referenced version is revalidated when its `validator` differs from the operator's `--server-image` (limits may change between releases), and an unreferenced one keeps its result (its `validator` field shows which release produced it) until it is bound. A version validated by an older validator remains `Validated` and mountable during revalidation.
    3.  For each such version the operator creates one `batch/v1` `Job` named `<skill>-validate-<hash>` (hash of version, digest and validator), owned by the `Skill` and labelled `app.kubernetes.io/managed-by: carton-operator`. Its pod mounts only that skill's OCI Image Volume at `/skills/<skill>`, uses the Skill's `imagePullSecrets` (after the [pull credential gate](#skill-registry-credentials)), runs the operator's `--server-image` with `carton-server validate --skills-dir=/skills`, and reuses the catalog pod hardening (`automountServiceAccountToken: false`, non-root, read-only root filesystem, dropped capabilities, `RuntimeDefault` seccomp, catalog default resources). Bounds: `backoffLimit: 2`, `activeDeadlineSeconds: 300`, `ttlSecondsAfterFinished: 600`.
    4.  `carton-server validate` writes a compact JSON report (`internal/validation`, at most 4096 bytes, the kubelet termination message limit) with the loaded skill's `frontmatter.name` or the quarantine reason and detail to `/dev/termination-log`. The operator reads it from the Job pod's `status.containerStatuses` (Pod cache restricted to its managed-by label, RBAC `pods` `get;list;watch`), never over the network, and re-checks `skillName` against the SEP-2640 name rules before trusting it.
    5.  Outcomes map to `status.versions[].state`: `Validated` (with `skillName`); `Invalid` with `reason` `InvalidSkill` or `LimitExceeded` from the report, `ImagePullFailed` when the Job pod is scheduled but never starts before `activeDeadlineSeconds` (unpullable digest, missing credentials, registry outage), `ValidationNotScheduled` when no pod was created or scheduled before the deadline (`ResourceQuota`, `LimitRange`, no fitting node), or `ValidationError` when the validator itself fails. Evictions, preemptions and node loss (`DisruptionTarget`) do not count against the Job's `backoffLimit` (`podFailurePolicy`). `Invalid` results are kept until the digest or validator changes, except `ImagePullFailed` and `ValidationNotScheduled`, which are retried 10 minutes after it was recorded while the version is referenced (registry outage, credentials fixed in a `Secret`); a publisher fixes a bad version by publishing a new version. The operator writes the result to `Skill.status` before deleting the finished `Job`, so a result is never lost, and requeues every 15 seconds while a `Job` runs so image pull errors (`ErrImagePull`, `ImagePullBackOff`) surface in the `Pending` entry's message.
*   **Propagation**: `Skill` status changes re-trigger the `SkillCatalogReconciler` (which then mounts or excludes the version) and the `SkillBindingReconciler` (`AwaitingValidation` -> `Bound`, `InvalidSkill` or `NameCollision`). While any targeting binding awaits validation, the catalog reports `Progressing=True` (`AwaitingValidation`).
*   **Accepted limits**:
    *   **Latency**: A version is validated when it is published, so binding it usually mounts it immediately. A binding only waits (image pull plus indexing, typically seconds) when it references a version still queued or running, for example right after publishing it.
    *   **Credentials**: The validation pod only receives the `Skill`'s `imagePullSecrets` (and node-level credentials), because one validation serves every catalog. A Skill whose registry is covered only by a catalog's `imagePullSecrets` fails validation with `ImagePullFailed` and must declare its credentials on the `Skill`, consistent with [Skill Registry Credentials](#skill-registry-credentials). The same applies to the `carton-server` image run by the Job: it must be pullable with node-level credentials or the Skill's Secrets, since catalog `imagePullSecrets` are not available to the Job.
    *   **Collision preemption**: Collision resolution follows the stateless `(binding.creationTimestamp, binding.metadata.name)` order. Editing an *older* binding to a version whose `frontmatter.name` collides, or an older binding finishing validation, makes it win and evicts the skill currently served under that name (see [Spec-Order Preemption](#risks--limits)). Preferring already mounted skills would require reading `SkillCatalog.status` back into resolution and was rejected.
    *   **Permissions and footprint**: The operator gains `batch` `jobs` (`get;list;watch;create;delete`), `pods` (`get;list;watch`) and `skills/status` (`update;patch`). Every published version is pulled once on the node running its Job, including versions never bound; a `Skill` with 50 versions therefore runs 50 short Jobs, at most 3 at a time.
    *   **Defense in depth only**: Startup validation in `carton-server` stays authoritative at runtime; validation `Job`s can only keep bad content from being mounted, never make the server accept it.
*   **Alternatives considered**: Validating only versions referenced by a `SkillBinding` (fewer pulls, but a broken version is only discovered when someone binds it, and every new binding waits for a Job); a `validate-skills` init container in catalog pods (reports details, but only after the skill is mounted, so the rollout still stalls and later changes still queue; it also repeats validation in every replica); one validation per `SkillBinding` (repeats work for every binding of the same immutable image); quarantining both colliding skills at runtime (evicts the skill already served instead of rejecting the newcomer).

#### E. Lifecycle Events & Serving Continuity

Resolution is stateless: every reconcile recomputes the mounted set from `SkillBinding`, `Skill`, `Secret` and `SkillCatalog` objects. Without further rules, **any missing link unmounts a skill that is currently served**, whether someone asked for it (unbinding) or not (a version pruned, a Skill deleted by mistake, a Secret rotated). The design therefore rejects as many harmful requests as possible at admission, and keeps serving through the failures that admission cannot see.

**Principles**

*   **P1 — Reject at admission what can be checked synchronously**: Following the CRD CEL immutability rules, requests that would break a reference held by a `SkillBinding` are refused by the API server with an explicit message, using `ValidatingAdmissionPolicy` (CEL, GA since Kubernetes 1.30, no webhook to operate). Skill *content* is never checked at admission: it is only validated by [validation `Job`s](#d-pre-mount-skill-validation), because pulling and indexing images synchronously is too costly.
*   **P2 — Dangling references are allowed where Kubernetes allows them**: Like a `RoleBinding` whose `ServiceAccount` or `Role` does not exist (yet), a `SkillBinding` may reference a `SkillCatalog` or a `Skill` that does not exist, so manifests can be applied in any order (GitOps, `kubectl apply -f dir/`). Deleting a `SkillCatalog` targeted by bindings is allowed; the bindings report `CatalogNotFound`.
*   **P3 — Explicit intent only**: A served skill stops being served only through an explicit action: deleting or unbinding the `SkillBinding`, removing the catalog from `catalogRefs`, deleting the `SkillCatalog`. Asynchronous failures that admission cannot see (a version still `Pending`, credentials broken after the fact, a race between two requests) keep the last served version and report `Degraded`.
*   **P4 — Last-known-good from observed state**: The version kept under P3 is read from the owned `Deployment` (observed state, annotated with the source binding, version, digest and pull Secrets of each mounted skill), never from `SkillCatalog.status`, so it survives status loss and operator restarts. A retained skill keeps claiming its Skill name, `frontmatter.name` and `maxSkills` slot before any new claim.
*   **P5 — No silent identity change**: When the `skill://<frontmatter.name>` URI switches to another `Skill`, the catalog emits a `Warning` Event (`SkillIdentityChanged`) naming the old and new Skill, version and digest. It compares the set recorded on the `Deployment` with the new projection, so an upgrade of the same Skill emits nothing.

**Admission policies (`config/admission/`, shipped and removed with the operator)**

A policy with `paramKind` set to a Carton CRD and `paramRef.selector: {}` is evaluated once per object of that kind in the request's namespace, and the request is admitted only if every evaluation passes. This expresses "no object references this" (universal checks) but not "an object named X exists" (existential checks), nor rules joining two kinds of objects.

| Policy | Matches | Params | Rejects when |
| :--- | :--- | :--- | :--- |
| `carton-skill-in-use` | `skills` `DELETE` | `SkillBinding` | a binding references the Skill. |
| `carton-skill-version-in-use` | `skills` `UPDATE` | `SkillBinding` | a binding references a version removed from `spec.versions`. |
| `carton-binding-version` | `skillbindings` `CREATE`, `UPDATE` | `Skill` | the referenced Skill exists but does not declare the version, or records it as `Invalid` in `status.versions`. |
| `carton-binding-version-conflict` | `skillbindings` `CREATE`, `UPDATE` | `SkillBinding` | another binding of the same Skill targets a common catalog with a different version. |
| `carton-binding-capacity` | `skillbindings` `CREATE`, `UPDATE` | `SkillCatalog` | a targeted catalog has `status.boundSkillCount >= maxSkills` and does not already mount the Skill. |
| `carton-catalog-capacity` | `skillcatalogs` `UPDATE` | none | `spec.maxSkills` is lowered below `status.boundSkillCount`. |
| `carton-pull-secret-in-use` | `secrets` `DELETE`, `UPDATE` (`objectSelector` on `mcp.kraftr.tech/skill-pull-secret=true`) | `Skill` | a Skill lists the Secret in `imagePullSecrets` and the request deletes it or removes the opt-in label. |

*   Policies with params skip requests whose namespace is terminating (`namespaceObject.status.phase == 'Terminating'`), so namespace deletion is never blocked, and use `parameterNotFoundAction: Allow` (no params, nothing to protect). Bindings use `validationActions: [Deny]`; administrators can switch a binding to `[Warn, Audit]` as a break-glass.
*   Updates are only checked for what they change: `carton-binding-version` checks a changed `skillRef.version`, `carton-binding-version-conflict` rejects only a conflict the request introduces, and `carton-binding-capacity` checks only newly targeted catalogs. A binding left in an inconsistent state by a race can therefore always be edited back.
*   Policies on Carton resources use `failurePolicy: Fail`; `carton-pull-secret-in-use` uses `Ignore`, so a policy error (for example the `Skill` CRD being removed first during uninstall) never blocks Secret writes.
*   Policies use the CEL variable `params` (one param object per evaluation) and are type-checked against the CRD schemas by the API server (`status.typeChecking`).
*   Upgrading duplicate bindings of the same Skill on one catalog (CUJ 2) requires deleting the duplicates first, since moving one of them alone creates a conflict.
*   **Limits**: Params are read from the API server's informer cache, so two concurrent requests (for example creating a binding while removing its version) can both pass; capacity checks use `SkillCatalog.status`, which lags behind pending bindings. The resolver stays authoritative and P3 covers the gap.
*   **Not covered without a webhook (deferred to v2)**: a binding to a Skill or catalog that does not exist (allowed by P2); a `frontmatter.name` collision (joins the bound version's `status.versions[].skillName` with the skills served by each targeted catalog); registry coverage by pull Secrets (requires decoding `.dockerconfigjson`, and joins a Skill with its Secrets). These remain reported on status.

**Lifecycle matrix**

| # | Event | Before this section | Rule |
| :--- | :--- | :--- | :--- |
| **Skill** | | | |
| S1 | `Skill` created, versions declared | Every version validated by a Job (≤ 3 concurrent); no rollout until bound | Unchanged. |
| S2 | `Skill` deleted while referenced | Accepted; **skill unmounted** | **Rejected** (`carton-skill-in-use`). |
| S3 | `Skill` deleted, not referenced | Deleted; Jobs garbage-collected | Unchanged. |
| S4 | Version appended | Validated eagerly; no rollout | Unchanged. |
| S5 | Referenced version removed from `spec.versions` | **Version unmounted** (`VersionNotFound`) | **Rejected** (`carton-skill-version-in-use`); P3 covers races. |
| S6 | Unreferenced version removed then re-added with another digest | Allowed; new digest validated | Allowed: no binding is affected; the new digest is validated before any binding can use it. |
| S7 | `spec.imagePullSecrets` changed so the registry is no longer covered | **Unmounted** (`MissingPullCredentials`) | P3: keep serving the mounted digest; bindings `MissingPullCredentials`, catalog `Degraded`. |
| **Validation** | | | |
| V1 | First binding to a version still `Pending` | `AwaitingValidation`; nothing mounted | Unchanged. |
| V2 | Binding moved to a version still `Pending` | **Previous version unmounted** | P3: previous version served until the new one is `Validated`. |
| V3 | Binding moved to an `Invalid` version | **Previous version unmounted** | **Rejected** (`carton-binding-version`); P3 covers a version that becomes `Invalid` afterwards. |
| V4 | Operator upgrade: new validator rejects a mounted version | Revalidated; becomes `Invalid`; unmounted | Unchanged: the new `carton-server` would quarantine it at startup anyway. Documented as an upgrade risk; a pre-upgrade check is deferred to v2. |
| V5 | Validation pod never scheduled (`ResourceQuota`, `LimitRange`, no node) | **Misreported as `ImagePullFailed`** | Reported `ValidationNotScheduled` (with the scheduler or quota hint) and retried like `ImagePullFailed`. |
| V6 | Validation pod evicted or node lost | Retried (`backoffLimit: 2`), then `ValidationError` | Job `podFailurePolicy` ignores `DisruptionTarget` failures: retried within `activeDeadlineSeconds` without consuming `backoffLimit`. |
| **SkillBinding** | | | |
| B1 | Binding created or moved to a valid version | Resolved; mounted once validated | Unchanged, subject to the binding policies. |
| B2 | Binding deleted | Unmounted | Unchanged (explicit). |
| B3 | `catalogRefs` entry removed | Unmounted from that catalog | Unchanged (explicit). |
| B4 | Binding to a missing Skill or catalog | `SkillNotFound` / `CatalogNotFound` | Unchanged (P2). |
| B5 | Binding creating a `VersionConflict` | Later binding excluded | **Rejected** (`carton-binding-version-conflict`); resolver unchanged for races. |
| B6 | Binding exceeding `maxSkills` | Later binding excluded (`MaxSkillsExceeded`) | **Rejected** (`carton-binding-capacity`); resolver unchanged for races. |
| B7 | Winner of a `NameCollision` unbound | Waiting binding served under the same `skill://` name | Allowed (the waiting binding is explicit) with a `Warning` Event (P5). |
| B8 | Older binding edited to a version whose `frontmatter.name` collides | **Preempts the skill currently served** | P4: retained skills win over later claims; the edited binding reports `NameCollision`. |
| **SkillCatalog** | | | |
| C1 | `SkillCatalog` deleted while targeted | Deployment and Service garbage-collected; bindings `CatalogNotFound` | Unchanged (P2). |
| C2 | `maxSkills` lowered | Latest bindings **unmounted** | **Rejected** below `status.boundSkillCount` (`carton-catalog-capacity`). |
| C3 | `replicas`, `imagePullSecrets` or `server.resources` changed | Scaled or rolled | Unchanged. |
| **Secrets & registry** | | | |
| R1 | Referenced pull Secret deleted or unlabeled | **Unmounted** (`MissingPullCredentials`) | **Rejected** (`carton-pull-secret-in-use`); rotate by updating the Secret in place. |
| R2 | Pull Secret updated so it no longer covers the registry | **Unmounted** | P3: keep serving; `MissingPullCredentials`, catalog `Degraded`. |
| R3 | Credentials expired, or image deleted from the registry after validation | Running pods unaffected; new or rescheduled pods `ImagePullBackOff` | Unchanged; surfaces as `RolloutStalled` or unavailable replicas. |
| **Operator & cluster** | | | |
| O1 | Operator down | Nothing reconciled; serving continues; admission policies still enforced by the API server | Unchanged. |
| O2 | `--server-image` changed | All catalogs roll; referenced versions revalidated | Unchanged; see V4. |
| O3 | Operator uninstalled | Nothing blocks | Unchanged: no finalizers; the admission policies are removed with the operator. |
| O4 | Namespace deleted | Everything deleted | Unchanged: policies skip terminating namespaces. |

**Implementation of P3/P4**

*   `reconcileDeployment` writes the mounted set on the owned `Deployment`'s metadata (annotation `mcp.kraftr.tech/served-skills`: JSON list of Skill, version, source binding, digest, `frontmatter.name` and pull Secrets), in the same update as the pod template. Metadata rather than the pod template, so a change of source binding alone does not roll the pods. A missing or unreadable annotation (first reconcile, or an operator version that did not write it) means nothing is retained.
*   `ResolveForCatalogServing` takes that set as input. A served skill whose **source binding** still targets the catalog and references the same Skill is an incumbent: it reserves its `frontmatter.name` and a `maxSkills` slot before bindings are processed. If no version of that Skill is accepted (rows S2/S5 races, S7, V2, V3, B8, R2, capacity races), the served entry stays accepted, flagged `Retained`, with the source binding's target state as `RetainedReason`. Deleting the source binding or removing the catalog from its `catalogRefs` ends the retention; so does the served version being revalidated `Invalid` (V4).
*   `SkillCatalog.status.boundSkills[]` gains `retained` and `retainedReason`. The binding target reports its real state (for example `AwaitingValidation`) and its message ends with `catalog <cat> keeps serving <skill>@<version> until then`. `Degraded` gains `RetainedSkills` (lowest precedence), except for `AwaitingValidation`, which is reported by `Progressing`.
*   Resolution stays deterministic for a given observed `Deployment`, and restart-safe because the `Deployment` is the source of truth for what is served. A reservation can make a later binding collide with a name its incumbent is moving away from; the next reconcile, triggered by the `Deployment` update, converges.

### 4. Common Go MCP Server Architecture (`cmd/server`)

`carton-server` has zero Kubernetes API dependencies, zero RBAC permissions (`automountServiceAccountToken: false`), runs as non-root (`65532:65532`) with a read-only root filesystem, and separates concerns across three internal packages:

#### A. Startup Indexing, SEP-2640 Verification & Quarantine (`internal/skills`)

Skill images must be standard OCI images with tar filesystem layers (e.g., `FROM scratch` without an OS base tree; not raw non-tar OCI artifact blobs) placing `SKILL.md` at `/` with files readable by UID/GID `65532`. `Skill.metadata.name` determines the pod mount directory (`/skills/<skill.Name>`) while `SKILL.md` YAML `frontmatter.name` determines the `skill://<name>/...` URI authority; the two identifiers are independent and correlated in `carton-server` startup logs. At startup, the loader enumerates immediate subdirectories under `--skills-dir` (treating a missing or empty root directory as an empty catalog):

1.  **Per-Skill Validation**: For each mounted subdirectory `<mountName>`:
    *   Opens the skill directory via OS-level root-contained directory access, rejecting top-level and nested symlinks (distinguishing escaping, dangling, cyclic, or top-level symlinks from in-tree symlinks and non-regular entries like sockets, devices, or FIFOs in structured logs).
    *   Enforces SEP-2640 and traversal ceilings: total regular files <= `512`, total uncompressed bytes <= `16 MiB` (including `SKILL.md`), total visited filesystem entries <= `2,048`, and max directory depth <= `32` (preventing empty-directory startup DoS).
    *   Requires `<mountName>/SKILL.md` (valid UTF-8 text), parses YAML frontmatter (`name` matching SEP-2640 lowercase alphanumeric single-hyphen identifier `<= 64` chars, non-whitespace `description <= 1024` runes, JSON-serializable frontmatter values, preserving extra keys).
    *   Streams each regular file once to compute its `sha256:<64 hex>` digest, byte size, UTF-8 text validity (rejecting NUL bytes for text), and MIME type via Go's `mime` registry (augmented for missing text extensions) falling back to content sniffing.
    *   Records any failing directory in `QuarantinedSkills` with a granular diagnostic sub-reason in structured logs mapped to 4 bounded Prometheus metric labels (`invalid_skill`, `limit_exceeded`, `name_collision`, `io_error`), and excludes it from the served catalog.
2.  **Deterministic Anti-Shadowing**: Groups individually valid skills by `frontmatter.name`. Whenever two or more mounted directories share the same `frontmatter.name`, **all** colliding directories are quarantined with `reason: "name_collision"` listing every colliding mount directory name. Neither skill is served.
3.  **Immutable Snapshot**: Builds a sorted, immutable `Catalog` mapping `skill://<frontmatter.name>/SKILL.md` -> skill manifest and `skill://<frontmatter.name>/<relpath>` (including `SKILL.md`) -> file metadata (`size`, `sha256`, `mimeType`, `isText`), retaining per-skill root-contained handles for runtime reads. No disk rescanning occurs during request handling.

#### B. SEP-2640 Protocol Layer (`internal/mcpserver`)

Built on `github.com/modelcontextprotocol/go-sdk` using typed custom method handlers (`mcp.AddReceivingCustomMethod` + `AddResourceTemplate`) rather than `go-sdk/extensions/skills` (see [Alternative L](#alternative-l-reusing-go-sdkextensionsskills-directly)):

*   **Stateless Transport**: Exposes stateless MCP Streamable HTTP (`JSONResponse: true`) at `POST /mcp` on port `8080`, eliminating per-replica `Mcp-Session-Id` affinity state (`go-sdk` returns `405 Method Not Allowed` on `GET`/`DELETE`).
*   **Capability Negotiation**: Advertises both `resources` and extension `io.modelcontextprotocol/skills`. Because stateless HTTP does not persist `initialize` state across requests, SEP-2640 `-32021` (missing client capability) is intentionally not enforced.
*   **`skills/list`**: Supports opaque cursor pagination (hard-capped page size `25`) over the sorted healthy skill list, returning `{ resultType: "complete", skills: [...], nextCursor?, ttlMs: 60000, cacheScope: "public" }`, where each skill lists `uri` (`skill://<name>/SKILL.md`), `frontmatter`, and `resources[]` (including `SKILL.md`, with `uri`, `digest: "sha256:..."`, `size`).
*   **`skills/get`**: Looks up a single skill by `params.uri` (`skill://<name>/SKILL.md`), returning `{ resultType: "complete", skill: {...}, ttlMs: 60000, cacheScope: "public" }` or JSON-RPC `-32602` (Invalid Params) if absent or quarantined.
*   **`resources/read` & `resources/list`**: `resources/list` returns an empty list (clients discover skill files via `skills/list` and `skills/get`). `resources/read` resolves `skill://<name>/<relpath>` by exact key lookup in the pre-computed `Catalog` map (zero runtime path joining; unknown or traversal URIs return `-32602`). For files larger than `256 KiB`, `resources/read` acquires a slot from a fixed large-read concurrency channel (`2` slots, bounded acquire timeout returning JSON-RPC `-32000` on saturation) so small `SKILL.md` reads never queue behind 16 MiB binary downloads. File bytes are read through the skill's root-contained handle without per-read re-hashing, returning raw UTF-8 `text` (including YAML frontmatter for `SKILL.md`) or base64 `blob` with `mimeType`.
*   **Protocol Telemetry**: MCP receiving middleware records bounded-cardinality Prometheus labels (`mcp_method`, `jsonrpc_error_code`) and emits structured JSON log fields (`mcp_method`, `skill_name`, `skill_uri`, `jsonrpc_error_code`, `duration_ms`).

#### C. HTTP Transport, Guardrails & Separate Admin Listener (`internal/httpserver`)

*   **MCP Listener (`:8080`)**: Wraps `go-sdk`'s Streamable HTTP `/mcp` handler (configured with a 1 MiB request-body limit and returning `405` on `GET`/`DELETE`) with standard `net/http` middleware (v2 extension point for OAuth/OIDC middleware):
    *   **Transport Access Logger**: Outermost counting `ResponseWriter` recording `http_status`, `duration_ms`, `response_bytes`, and `user_agent` for all responses including rejections (never logging payload bodies).
    *   **`Origin` Header Check**: Rejects any non-empty `Origin` header with `403 Forbidden` to prevent cross-origin browser CSRF/`POST` requests (including over local `kubectl port-forward`).
    *   **In-Flight Concurrency Semaphore**: Fixed `16`-slot HTTP concurrency cap spanning full SDK serialization and response flush, returning `503 Service Unavailable` with `Retry-After: 1` when saturated.
    *   **Timeouts & Drain**: Explicit HTTP server timeouts and graceful `SIGTERM` drain.
*   **Internal Admin Listener (`:9090`, never exposed on the MCP `Service`)**:
    *   `GET /healthz`: Liveness probe returning `200 OK` while the HTTP event loop is responsive.
    *   `GET /readyz`: Strict readiness probe returning `200 OK` only when initial `/skills` indexing has completed **and** `quarantinedSkills == 0` (including empty 0-skill catalogs); returns `503` otherwise so broken upgrades or colliding skills halt rollouts on the surge pod while preserving healthy existing replicas.
    *   `GET /metrics`: Prometheus metrics endpoint exporting bounded-cardinality metrics only.

## Alternatives Considered

### Alternative A: Storing Skill Payloads in etcd (Inline `Skill` CRs, `ConfigMap`s, or `SkillResource` CRs)

*   **Pros**: Keeps skill content entirely inside Kubernetes with no external OCI registry dependency.
*   **Cons**: SEP-2640 permits up to 16 MiB and 512 text or binary files per skill (~21.3 MiB after base64 encoding), exceeding etcd's ~1.5 MiB single-object ceiling immediately. Sharding payloads across multiple `ConfigMap` or `SkillResource` objects approaches etcd's 2 GiB default cluster quota at ~100 max-size skills, inflates API server watch caches and operator memory, introduces non-atomic updates (torn reads and SHA-256 digest mismatches), and forces a breaking v2 schema migration.
*   **Reason for Rejection**: Etcd is unsuitable for multi-megabyte binary skill trees; digest-pinned OCI images (`1 Skill version = 1 OCI image`) remove bulk skill payloads from etcd and provide atomic image layers.

### Alternative B: Label Selectors on `SkillCatalog` or Inline `skillRefs` Inside `SkillCatalog`

*   **Pros**: Requires only two CRDs (`Skill` and `SkillCatalog`). Label selectors allow automatic exposure when matching labels are applied to a new `Skill`.
*   **Cons**: Label selectors allow any actor with write permission on `Skill` labels in the namespace to inject untrusted skills into all matching catalogs, risk silent LLM token bloat from overly broad or empty (`{}`) selectors, and obscure static auditability ("where is this skill exposed?"). Inline `skillRefs` inside `SkillCatalog` prevent separating Kubernetes RBAC between catalog infrastructure owners (`SkillCatalog`) and governance teams controlling skill exposure (`SkillBinding`).
*   **Reason for Rejection**: RBAC role separation and explicit exposure auditability require a dedicated `SkillBinding` CRD modeled on Kubernetes `RoleBinding`.

### Alternative C: Strict 1:1 `SkillBinding` (`1 skillRef` -> `1 catalogRef`)

*   **Pros**: Enables native CRD `selectableFields` queries in both directions (`spec.skillRef.name` and `spec.catalogRef.name`), with a single flat `.status` per binding.
*   **Cons**: Forces `N_skills x N_catalogs` YAML objects even when a single governance team manages exposure centrally (e.g., 30 skills across 5 catalogs = 150 objects).
*   **Reason for Rejection**: Kubernetes `RoleBinding`-style 1:N (`1 skillRef` -> `N catalogRefs[]`, evaluated as an idempotent union) subsumes 1:1—teams can still create single-target `SkillBinding` objects for isolated GitOps workflows—while avoiding mandatory object sprawl when centrally managed.

### Alternative D: Single-Version Mutable `Skill.spec.image`, Strictly Append-Only `versions[]`, or One Immutable `Skill` CR Per Version

*   **Pros**: Single-version `Skill.spec.image` simplifies v1 reconciliation; strictly append-only `versions[]` blocks remove-then-re-add mutation via CEL alone; one `Skill` CR per version keeps `Skill.spec` flat with `self == oldSelf` immutability.
*   **Cons**: Single-version mutable `Skill.spec.image` propagates breaking instruction changes across every bound catalog at once and forces a breaking v2 CRD migration when multi-version pinning is needed. Strictly append-only `versions[]` prevents pruning unused versions until `maxItems` is exhausted. One `Skill` CR per version forces version numbers into `metadata.name`, requires mutating `skillRef.name` on upgrade, and fragments logical skill auditing.
*   **Reason for Rejection**: Versioned entries inside `Skill.spec.versions[]` (with single-step CEL immutability and removal of any version entry allowed in v1) avoid a breaking v2 CRD migration, enable pre-mount `VersionConflict` detection, and support `selectableFields` auditing on `(name, version)` while accepting the v1 two-step mutation caveat documented in [Risks & Limits](#risks--limits).

### Alternative E: Python / FastMCP Runtime or Polyglot Go Operator + Rust Server

*   **Pros**: [FastMCP](https://github.com/PrefectHQ/fastmcp) (a Python MCP framework) provides built-in skill-directory abstractions; Rust offers low memory overhead for the HTTP data plane.
*   **Cons**: Python carries higher baseline RAM per `SkillCatalog` pod plus CPU-bound base64 encoding blocking a single-threaded asyncio event loop and transient allocation overhead on 16 MiB binary JSON-RPC payloads. Splitting into a Go operator plus a Rust server introduces a polyglot build, two toolchains, and schema/contract drift risk.
*   **Reason for Rejection**: A single Go module (`controller-runtime` operator + compiled Go MCP server on `github.com/modelcontextprotocol/go-sdk`) reduces per-pod memory compared to an interpreted runtime while sharing one toolchain and test pipeline.

### Alternative F: ToolHive `MCPServer` Directly or Zero-Operator Alternatives

*   **Pros**: Deploying the compiled MCP server via the existing `MCPServer` CRD from [Stacklok ToolHive](https://github.com/stacklok/toolhive) (a Kubernetes MCP operator) removes custom operator development; zero-operator approaches (Claude Code private Git plugin marketplaces or a single stateless HTTP server reading Git/S3) eliminate CRDs altogether.
*   **Cons**: Using ToolHive `MCPServer` directly removes the `Skill` and `SkillBinding` CRDs, forcing manual OCI volume lists in every catalog manifest and losing Kubernetes RBAC separation for skill binding. Zero-operator alternatives drop native Kubernetes GitOps alignment and cluster-level RBAC governance.
*   **Reason for Rejection**: Declarative Kubernetes CRDs with RBAC role separation are core requirements; ToolHive's workload layout (common server image + OCI volumes + bounded pod overrides) is adopted as an architectural pattern instead.

### Alternative G: Shared Multi-Tenant MCP Gateway Deployment

*   **Pros**: Serves all `SkillCatalog` instances from one horizontally scaled Deployment routed by URL path/host (`/mcp/<catalog>`), avoiding linear pod/IP growth across domains.
*   **Cons**: Widens failure blast radius across domains, couples dynamic catalog hot-reload and custom OCI fetching/caching into the Go server binary, and increases v1 implementation scope.
*   **Reason for Rejection**: For MVP v1, `1 SkillCatalog = 1 Deployment` keeps the data plane stateless and Kubernetes-agnostic via native OCI Image Volumes, while keeping `SkillCatalog.spec` free of pod-level rate/concurrency knobs so a shared gateway topology remains viable later.

### Alternative H: Sidecar Sync (`git-sync` / OCI Syncer) or `PVC ReadWriteMany` Storage

*   **Pros**: Works on Kubernetes clusters older than v1.33 without requiring native OCI Image Volumes (`volumes[].image`), and allows in-place updates without pod restarts.
*   **Cons**: Sidecars require extra containers, duplicate downloads per replica, and custom reload coordination; `PVC ReadWriteMany` requires an RWX-capable StorageClass, shared-filesystem latency, and atomic symlink coordination.
*   **Reason for Rejection**: Native Kubernetes OCI Image Volumes (`volumes[].image`, KEP-4639) delegate image pulling, node-level layer caching, and `imagePullSecrets` to kubelet/containerd with zero sync code (accepting Kubernetes 1.33+/1.36+ with a compatible CRI as a prerequisite and rolling restarts on binding updates).

### Alternative I: Synchronous Validating Admission Webhook and Partial-Quarantine Readiness

*   **Pros**: A validating admission webhook could reject malformed OCI images or deletion of bound versions at `kubectl apply` time; returning `/readyz = 200 OK` on partial quarantine allows cold-starting a brand-new catalog containing one broken skill alongside healthy ones.
*   **Cons**: Downloading and hashing 16 MiB / 512 files inside a synchronous admission webhook risks 10–30s API server timeouts, OOM kills, and cluster write outages during registry outages or latency spikes. Allowing partial-quarantine pods to pass `/readyz` defeats `maxUnavailable: 0` rollout protection: upgrading an active skill to a malformed image or binding a colliding skill CR passes `/readyz`, terminates healthy prior replicas, and silently drops active production skills.
*   **Reason for Rejection**: Admission webhooks are deferred to post-v1; referential checks that need no image access (deleting a bound version) are enforced by `ValidatingAdmissionPolicy` instead. Asynchronous [Pre-Mount Skill Validation](#d-pre-mount-skill-validation) keeps malformed and colliding skills out of pod specs without blocking API writes, and strict `/readyz` (`quarantinedSkills == 0`) paired with `maxUnavailable: 0, maxSurge: 1` remains the runtime backstop protecting running replicas.

### Alternative J: CRD Naming (`McpServer` and `MCPSkillCatalog`)

*   **Pros**: `McpServer` directly references the deployed MCP server process; `MCPSkillCatalog` carries the `MCP` prefix in the Kind name.
*   **Cons**: `McpServer` is misleading because the resource serves only SEP-2640 skills (never arbitrary MCP tools) and collides with `MCPServer` CRDs in ToolHive, `kmcp` (a Kubernetes MCP operator), and OpenDataHub (a Kubernetes AI platform). `MCPSkillCatalog` breaks symmetry with `Skill` and repeats the protocol already carried in the API group (`mcp.kraftr.tech`).
*   **Reason for Rejection**: `SkillCatalog` pairs with `Skill` and `SkillBinding` under `mcp.kraftr.tech/v1alpha1`.

### Alternative K: Stateful (Sticky-Session) MCP Streamable HTTP

*   **Pros**: Persists `initialize` capability state per `Mcp-Session-Id` (enabling strict SEP-2640 `-32021` enforcement) and pins a client's multi-request sequence to one replica.
*   **Cons**: Requires sticky load-balancing or session-affinity infrastructure, breaks client sessions with `404` / stale-session errors on pod restarts and rolling updates, and complicates horizontal scaling behind standard Kubernetes `ClusterIP` Services.
*   **Reason for Rejection**: Stateless Streamable HTTP (`Stateless: true`) removes session-affinity infrastructure and survives rolling updates without stale-session errors, accepting the `-32021` waiver and rolling-update mixed-version window documented in [Risks & Limits](#risks--limits).

### Alternative L: Reusing `go-sdk/extensions/skills` Directly

*   **Pros**: Reuses upstream Go SDK wire structs and skill-handler scaffolding if maintained in lockstep with SEP-2640 revisions.
*   **Cons**: Couples the server to upstream `extensions/skills` lifecycle assumptions (stateful `-32021` session-capability enforcement, per-request disk reads rather than startup-only anti-shadowing snapshots, and no built-in large-file read concurrency throttling).
*   **Reason for Rejection**: Implementing typed custom handlers on `go-sdk`'s `AddReceivingCustomMethod` and `AddResourceTemplate` primitives keeps stateless HTTP semantics, deterministic startup quarantine, and bounded large-file reads under Carton's direct control.

## Non-Functional Requirements

### Security & Privacy

*   **Exposure, `Origin` Validation & Container Hardening**: Only `ClusterIP` `:8080` (`/mcp`) is exposed via `Service`; `:9090` stays pod-internal. `carton-server` rejects any non-empty `Origin` header with `403 Forbidden` (blocking cross-origin browser CSRF/`POST` requests, alongside `405` on `GET`/`DELETE`) and runs as UID/GID `65532` with `automountServiceAccountToken: false`, `runAsNonRoot: true`, `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities.drop: ["ALL"]`, and `seccompProfile: RuntimeDefault`.
*   **`kubectl port-forward` vs. Production Access**: `kubectl port-forward` is scoped to local development and smoke testing only—granting `pods/portforward` RBAC in a catalog namespace bypasses `NetworkPolicy`, exposes both `:8080` and pod-internal `:9090`, and drops tunnels when the target pod restarts during rolling updates. For production access, expose catalogs through an in-cluster `Ingress` or Gateway API `HTTPRoute` paired with `NetworkPolicy` isolating `:8080` to authorized client namespaces and `:9090` to metrics scrapers.
*   **Data Privacy in Logs**: Structured JSON logs record `mcp_method`, `skill_name`, `skill_uri`, `http_status`, `duration_ms`, `response_bytes`, and `jsonrpc_error_code`, and omit raw `SKILL.md` or supporting file contents.

### Performance, Memory & LLM Token Economics

*   **Pod Footprint & Memory Budget**: `carton-server` uses an initial design budget of `64Mi` memory request and `512Mi` memory limit (to be validated under load profiling). Startup indexing hashes files once without retaining payloads in heap; an HTTP in-flight semaphore (`16` slots spanning serialization and socket writes, `503` on saturation) plus a narrow `2`-slot large-read cap (`--max-concurrent-large-reads=2`, 5s acquire timeout, applied only to `resources/read` files `> 256 KiB`) bound peak memory for simultaneous 16 MiB binary JSON/base64 serializations without starving small `SKILL.md` reads, alongside `go-sdk`'s 1 MiB request-body cap.
*   **MVP v1 Scale Target**: Targets up to `20` `SkillCatalog` instances per namespace, up to `50` bound skills per catalog (`maxSkills`), and up to `200` `Skill`/`SkillBinding` CRs per namespace. Beyond this envelope, evaluate the shared gateway topology in [Future Improvements](#future-improvements).
*   **LLM Context Window Protection**: `SkillCatalog.spec.maxSkills` (default `25`, max `50`) caps mounted volumes and catalog size; `SKILL.md` frontmatter `description` is capped at 1,024 runes; and `skills/list` enforces cursor pagination with page size `25`.

### Observability & Incident Triage

*   **Bounded-Cardinality Telemetry**: Because MCP Streamable HTTP returns HTTP `200 OK` on JSON-RPC errors, protocol metrics (`mcp_requests_total`, `mcp_request_duration_seconds`) are recorded in `internal/mcpserver` with allowlisted `mcp_method` labels (`"unknown"` fallback), wire bytes (`http_response_bytes`) are recorded once in `internal/httpserver` (buckets `1 KiB`–`32 MiB`), and startup gauges (`carton_skills_loaded`, `carton_skills_quarantined{reason}`, zero-initialized across 4 coarse reasons: `invalid_skill`, `limit_exceeded`, `name_collision`, `io_error`, with granular sub-reasons in structured `ERROR` logs) expose catalog state. Unbounded values (raw URIs, client IPs) are forbidden as metric labels. OpenTelemetry distributed tracing is deferred to post-v1.
*   **Operator Telemetry**: Standard `controller-runtime` workqueue depth, reconcile latency, and error metrics are exposed on the operator metrics endpoint.
*   **Probes**: Liveness (`/healthz`) checks HTTP event-loop responsiveness only; Readiness (`/readyz`) returns `200 OK` only when indexing is complete and `quarantinedSkills == 0`. No `startupProbe` is configured so quarantined pods stay alive for `/metrics` scraping and log inspection.

### Rollout, Version Skew & Rollback

*   **Stateless Rolling Updates & Graceful Drain**: Stateless Streamable HTTP with `maxUnavailable: 0, maxSurge: 1` and Kubernetes native `preStop.sleep` (5s) plus `SIGTERM` handling (transitions `/readyz` to `503` and drains in-flight requests for up to 15s within `terminationGracePeriodSeconds: 30`) minimizes mid-transfer resets and keeps existing replicas serving if new pods fail image pull or strict `/readyz`.
*   **Operator-to-Server Contract**: Each operator release pins the `carton-server` image via `--server-image` and evolves CLI flags backward-compatibly across server releases.
*   **Uninstall & Rollback**: Omitting custom finalizers avoids operator finalizer deadlocks during uninstall or rollback; owned `Deployment` and `Service` objects are garbage-collected via `OwnerReferences`.
*   **End-User Local Skill Migration**: Developers migrating from ad-hoc local Claude Code skills may hit local-vs-MCP skill name collisions; rollout guidance in `README.md` must instruct users to disable or remove conflicting local skill folders when connecting to a managed `SkillCatalog`.

## Risks & Limits

*   **Kubernetes & CRI Prerequisites**:
    *   **Risk / Limit**: Native OCI Image Volumes (`volumes[].image`, KEP-4639) require Kubernetes `>= 1.33` (Beta feature gate enabled) or `>= 1.36` (GA) **and** a compatible container runtime (`containerd >= 2.1` or `CRI-O >= 1.31`), which may lag on managed Kubernetes offerings (EKS/GKE/AKS).
    *   **Mitigation**: Document exact pre-install cluster/CRI version verification commands in `README.md` so unsupported clusters fail fast before deploying catalogs.
*   **`ImagePullBackOff` All-or-Nothing Blast Radius**:
    *   **Risk / Limit**: Kubelet mounts all `volumes[].image` entries before starting `carton-server`. One unpullable digest (deleted/GC'd image, expired `imagePullSecret`, registry outage or 429) stalls new pods in `ImagePullBackOff`, blocking node drains or cold scale-ups.
    *   **Mitigation**: The [pull credential gate](#skill-registry-credentials) keeps a Skill whose declared Secrets do not cover its registry out of the pod spec entirely, and [validation `Job`s](#d-pre-mount-skill-validation) pull every version before it is mounted (`ImagePullFailed`). A digest deleted *after* validation can still stall a rollout. `maxUnavailable: 0` and `pullPolicy: IfNotPresent` preserve existing running replicas during rollouts and cached restarts; `progressDeadlineSeconds: 120` surfaces `RolloutStalled` within 2 minutes, and operators remove or fix the offending `SkillBinding` via the triage runbook.
*   **Strict `/readyz` Cold-Start & Head-of-Line Rollout Limit**:
    *   **Risk / Limit**: Under strict `/readyz` (`quarantinedSkills == 0`), a brand-new `SkillCatalog` (with zero prior healthy replicas) containing one invalid or colliding skill stays unready, and an existing catalog's subsequent valid binding changes queue behind `RolloutStalled`.
    *   **Mitigation**: [Pre-Mount Skill Validation](#d-pre-mount-skill-validation) keeps invalid and colliding skills out of pod specs, so this only happens when runtime validation disagrees with the validation `Job`. Surge pods remain alive (no `startupProbe`) with `/metrics` (`carton_skills_quarantined`) and structured `ERROR` startup logs identifying the exact quarantined mount directory and rule violated so operators can unbind or fix it quickly.
*   **Single-Step CEL Immutability Limitation (v1)**:
    *   **Risk / Limit**: CRD CEL compares only `oldSelf` vs. `self` on a single write, so a publisher can delete an *unreferenced* version `X` and re-add it with a new digest in a second write (or delete and recreate an unreferenced `Skill` CR). Referenced versions and Skills cannot be removed (`carton-skill-version-in-use`, `carton-skill-in-use`).
    *   **Mitigation**: The new digest is validated before any binding can use it, and governors pin bindings knowingly. Restrict `Skill` write RBAC to trusted CI/publishers via the generated `skill-editor-role` and Kubernetes audit logs.
*   **Untrusted OCI Registries & Node `DiskPressure`**:
    *   **Risk / Limit**: Because kubelet pulls and unpacks OCI layers before `carton-server` enforces 16 MiB / 512-file limits, a `Skill` referencing an untrusted registry or oversized layer bomb can consume worker-node ephemeral storage (`DiskPressure`) or trigger unauthorized outbound pulls.
    *   **Mitigation**: Apply a Kubernetes native `ValidatingAdmissionPolicy` (CEL, GA in Kubernetes 1.30+, zero webhook code) restricting `Skill.spec.versions[].image` to approved internal registry prefixes, combined with registry size quotas and `Skill` write RBAC.
*   **Spec-Order Preemption During Conflicts or Overflow**:
    *   **Risk / Limit**: Because catalog resolution is a stateless function of `spec` sorted by `(binding.creationTimestamp, binding.metadata.name)`, editing an older multi-target `SkillBinding` to append a catalog (or resolving a previously dangling older binding) can preempt a newer active binding while the catalog is in `Degraded=True` conflict (version or `frontmatter.name`) or `maxSkills` overflow. An older binding whose version finishes validation behaves the same way.
    *   **Mitigation**: Operators alert on `SkillCatalog` `Degraded=True` (`NameCollision`, `VersionConflict`, `MaxSkillsExceeded`, `UnresolvedBindings`) and resolve conflicting or overflowing `SkillBinding` objects promptly before mutating older bindings.
*   **Single-Namespace RBAC Scope & Cross-Catalog Exposure**:
    *   **Risk / Limit**: Standard Kubernetes RBAC cannot restrict `SkillBinding` writes by `spec.catalogRefs[].name` within a single namespace; an actor with `SkillBinding` write access in a shared namespace can exhaust another catalog's `maxSkills` or bind a colliding skill (stalling rollouts).
    *   **Mitigation**: Use per-domain namespaces for strict multi-team RBAC isolation in v1 (duplicating `Skill` CRs) until `ClusterSkill` lands in v2, and rely on strict `/readyz` + `maxUnavailable: 0` to keep live replicas serving during colliding-skill stalls.
*   **Rolling-Update Torn-Read Window**:
    *   **Risk / Limit**: Because SEP-2640 `skill://<name>/<relpath>` URIs are unversioned and stateless HTTP routes requests across replicas, clients reading manifests during a version upgrade (or honoring cached `ttlMs: 60000` manifests afterward) can hit mixed old/new replicas and receive SHA-256 mismatches or `-32602` errors.
    *   **Mitigation**: Clients recover by refetching `skills/get` or `skills/list` on digest mismatch or `-32602`; document this expected retry behavior in `README.md`.
*   **Topology Scale Envelope & Concurrent Rollout Fan-Out**:
    *   **Risk / Limit**: `1 SkillCatalog = 1 Deployment` scales pods, cluster IPs, and cold-start image pulls linearly with catalog count and bound skills (`maxSkills <= 50`). Updating a multi-target `SkillBinding` (up to 50 catalogs) or upgrading `carton-operator`'s `--server-image` triggers concurrent Kubernetes Deployment rollouts across all affected catalogs at once.
    *   **Mitigation**: Stay within the MVP v1 scale target (`<= 20` catalogs per namespace), schedule `--server-image` upgrades during maintenance windows with registry pull headroom, and evaluate the shared gateway topology in [Future Improvements](#future-improvements) for higher catalog counts.
*   **External Spec & Client Coupling**:
    *   **Risk / Limit**: The upstream `modelcontextprotocol/ext-skills` specification (`specification/beta/skills.mdx`) is in the **Beta** extension lifecycle stage where revisions may change wire semantics, and stateless Streamable HTTP compatibility between `github.com/modelcontextprotocol/go-sdk` and Claude Code is not yet verified.
    *   **Mitigation**: Validate wire compatibility directly against Claude Code during Phase 1 and Phase 4 end-to-end verification before tagging v1.

## Additional Resources

*   Predecessor ideation brief: [concepts_brief.md](concepts_brief.md)
*   MCP Skills Extension specification (SEP-2640, `io.modelcontextprotocol/skills`, `specification/beta/skills.mdx`, Beta stage): [modelcontextprotocol/ext-skills](https://github.com/modelcontextprotocol/ext-skills)
*   Official Go MCP SDK (`v1.9.0`): [modelcontextprotocol/go-sdk](https://github.com/modelcontextprotocol/go-sdk)
*   Kubernetes OCI Image Volumes (KEP-4639, Beta v1.33 / GA v1.36): [Kubernetes Image Volumes](https://kubernetes.io/docs/tasks/configure-pod-container/image-volumes/)
*   Kubernetes CRD `selectableFields` (GA v1.32): [Kubernetes Custom Resources — Selectable Fields](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#selectable-fields)
*   Stacklok ToolHive Kubernetes Operator (workload layout reference): [stacklok/toolhive](https://github.com/stacklok/toolhive)
*   FastMCP Python MCP framework (alternative runtime reference): [PrefectHQ/fastmcp](https://github.com/PrefectHQ/fastmcp)

## Future Improvements

*   **Validating Admission Webhook (v2)**: Reject at admission what `ValidatingAdmissionPolicy` cannot express: bindings to a `Skill` or catalog that does not exist (if GitOps ordering allows it), `frontmatter.name` collisions, and registry coverage by pull Secrets; optionally block digest reuse of a previously published version, and check which mounted versions a new validator would reject before an operator upgrade.
*   **OCI Image Preloading**: Evaluate a node-level image preloading strategy to reduce cold-start pull bursts and improve resilience against transient registry outages.
*   **Endpoint Authentication & Authorization (v2)**: Add opt-in per-`SkillCatalog` OIDC/OAuth2 `net/http` middleware, policy authorization, `cacheScope: "private"` on authenticated responses (preventing shared-cache leakage), a permissive dual-mode rollout phase, and CRD API versioning / fail-closed rollback checks so older operators never silently reconcile authenticated v2 CRs back to unauthenticated mode.
*   **Cross-Namespace Enterprise Sharing (`ClusterSkill`)**: Introduce a cluster-scoped `ClusterSkill` CRD referenced by namespaced `SkillBinding` objects (mirroring Kubernetes `ClusterRole` + `RoleBinding`), using flat prefixed pod mount paths (`/skills/ns-<name>` vs. `/skills/cluster-<name>`) to prevent collisions while preserving the flat 1-level `--skills-dir` scanner.
*   **External Network Exposure & Shared Gateway Topology**: Add optional Gateway API `HTTPRoute` / `Ingress` provisioning and an optional shared multi-tenant MCP router pool behind `SkillCatalog` for high-domain-count clusters.
*   **OpenTelemetry Distributed Tracing**: Add opt-in OTLP tracing export once a deployment-side collector contract is defined.
*   **Dynamic Hot-Reload Option**: Add an opt-in snapshot/cache sync mechanism if rolling restarts on frequent `SkillBinding` updates become disruptive for high-churn domains.

--------------------------------------------------------------------------------

## Detailed Implementation Plan

Implementation is partitioned into four incremental phases inside a single Go module (`github.com/kraftr-tech/carton`, Go `1.27`). Each phase leaves the repository buildable and testable.

*   **Phase 1 (Kubebuilder Init, Toolchain & Core SEP-2640 Server)**: Initialize the empty repository with `kubebuilder init --domain kraftr.tech --repo github.com/kraftr-tech/carton --license apache2 --owner "Kraftr"`. Remove Kubebuilder's unused scaffolds (`.github/workflows/`, `Makefile`, `Dockerfile`, `cmd/main.go`, `test/`, `config/network-policy/`, `config/prometheus/`, `config/default/metrics_service.yaml`, `config/default/manager_metrics_patch.yaml`, `config/rbac/metrics_auth_role.yaml`, `config/rbac/metrics_auth_role_binding.yaml`, `config/rbac/metrics_reader_role.yaml`) and immediately prune their references from `config/default/kustomization.yaml` and `config/rbac/kustomization.yaml`, keeping `PROJECT`, `.gitignore`, `.dockerignore`, `hack/boilerplate.go.txt`, and the trimmed `config/{default,crd,rbac,manager}` base (including `config/crd/kustomizeconfig.yaml`). Configure `mise.toml`, `Taskfile.yml`, `.golangci.yml`, and implement `internal/skills`, `internal/mcpserver`, `internal/httpserver`, and `cmd/server` with unit/protocol tests. Checkpoint: `go build ./...` and `go test -race ./internal/skills/... ./internal/mcpserver/... ./internal/httpserver/...` pass, and a local binary serves a sample skills folder to Claude Code over HTTP.
*   **Phase 2 (CRD Schemas, OpenAPI/CEL Markers & Generated Manifests)**: Scaffold the three APIs with `kubebuilder create api --group mcp --version v1alpha1 --kind <Kind> --resource=true --controller=false` for `Skill`, `SkillCatalog`, and `SkillBinding` (keeping Kubebuilder's generated per-CRD `config/rbac/*_{admin,editor,viewer}_role.yaml` manifests); rename generated sample files (`mcp_v1alpha1_*.yaml` -> `skill.yaml`, `skillcatalog.yaml`, `skillbinding.yaml`), add `config/samples/namespace.yaml` (`platform-skills`), and update `config/samples/kustomization.yaml`. Complete `api/v1alpha1/*_types.go` with OpenAPI patterns, `MinLength`/`MaxLength`, per-item `O(1)` CEL transition and naming rules, `+kubebuilder:selectablefield`, `+kubebuilder:printcolumn`, and map-list markers, then generate deepcopy code and CRD YAML manifests. Checkpoint: `task generate manifests` followed by `git diff --exit-code` (once committed) confirms generated files are up to date, `kustomize build config/crd` succeeds, and `go build ./api/...` passes.
*   **Phase 3 (Operator Controllers & `envtest` Integration)**: Implement the deterministic resolver, `SkillCatalogReconciler`, `SkillBindingReconciler`, `cmd/operator`, Kustomize RBAC/manager/sample manifests, and `//go:build integration` `envtest` suite. Checkpoint: `task test test-integration lint` passes.
*   **Phase 4 (Multi-Arch Container Images, Documentation & E2E Cluster Verification)**: Build multi-arch distroless Dockerfiles (`TARGETOS`/`TARGETARCH`) for operator and server, write `README.md` with persona RBAC mapping, Claude Code setup, and SRE triage runbook, and verify end to end on Kubernetes 1.33+/1.36+. Checkpoint: multi-arch image builds succeed, operator deploys to Kubernetes 1.33+/1.36+, and Claude Code discovers and invokes a bound skill end to end.

### Target Files to Create/Modify

#### 1. `go.mod`, `go.sum`, `PROJECT`, `.gitignore`, `.dockerignore`, and `hack/boilerplate.go.txt` (`Create`)

*   **Type / Scope**: Go Module & Kubebuilder Project Metadata
*   **Proposed Changes**: Generated by `kubebuilder init` for module `github.com/kraftr-tech/carton` (Go `1.27`), `domain: kraftr.tech`, group `mcp`, version `v1alpha1`, resources `Skill`, `SkillCatalog`, `SkillBinding`. Pin direct dependencies: `sigs.k8s.io/controller-runtime v0.24.0`, `k8s.io/api v0.36.0`, `k8s.io/apimachinery v0.36.0`, `k8s.io/client-go v0.36.0`, `github.com/modelcontextprotocol/go-sdk v1.9.0`, `gopkg.in/yaml.v3 v3.0.1`, and `github.com/prometheus/client_golang v1.22.0` (transitive versions and checksums locked in `go.mod`/`go.sum` via `go mod tidy`). Keep `.gitignore` (ignoring `bin/`, `cover.out`) and `.dockerignore`.

#### 2. `mise.toml` and `mise.lock` (`Create`)

*   **Type / Scope**: Toolchain & Dev Dependency Management (`mise`)
*   **Proposed Changes**: Declare `[tools]` in `mise.toml` and pin every entry in `mise.lock` at Phase 1 initialization so `mise install` provisions matching tool versions locally and in CI: `go = "1.27.4"`, `kubebuilder` (v4), `kustomize` (v5), `task` (v3), `golangci-lint` (v2), `kubectl` (v1.36), `kind`, `"go:sigs.k8s.io/controller-tools/cmd/controller-gen" = "v0.21.0"` (aligned with Go `1.27` and `k8s.io/api v0.36.0`, supporting `+kubebuilder:selectablefield`), and `"go:sigs.k8s.io/controller-runtime/tools/setup-envtest"` (exact commit/tag from `release-0.24`).

#### 3. `Taskfile.yml` (`Create`)

*   **Type / Scope**: Build, Codegen & Deploy Automation (`go-task`)
*   **Proposed Changes**: Replace Kubebuilder's generated `Makefile` with Taskfile v3 tasks and vars (`OPERATOR_IMG: ghcr.io/kraftr-tech/carton-operator:dev`, `SERVER_IMG: ghcr.io/kraftr-tech/carton-server:dev`, `ENVTEST_K8S_VERSION: 1.36.x`):
    *   `manifests`: `controller-gen crd rbac:roleName=manager-role paths="./..." output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac`
    *   `generate`: `controller-gen object:headerFile="hack/boilerplate.go.txt" paths="./..."`
    *   `fmt`, `vet`, `lint` (`golangci-lint run`)
    *   `test`: `go test -race -coverprofile=cover.out ./internal/skills/... ./internal/mcpserver/... ./internal/httpserver/... ./internal/controller/...`
    *   `test-integration`: `ENVTEST_K8S_VERSION={{.ENVTEST_K8S_VERSION}} KUBEBUILDER_ASSETS="$(setup-envtest use {{.ENVTEST_K8S_VERSION}} -p path)" go test -tags=integration -race ./internal/controller/...` (when `ENVTEST_K8S_VERSION` is overridden to `1.33.x`–`1.35.x`, `suite_test.go` appends `--feature-gates=ImageVolume=true`)
    *   `install` / `uninstall`: `kustomize build config/crd | kubectl apply/delete -f -`
    *   `deploy` / `undeploy`: `kustomize build config/default | kubectl apply/delete -f -`
    *   `build-operator` (`go build -o bin/carton-operator ./cmd/operator`), `build-server` (`go build -o bin/carton-server ./cmd/server`), `docker-build-operator` (`docker build -f Dockerfile.operator -t {{.OPERATOR_IMG}} .`), `docker-build-server` (`docker build -f Dockerfile.server -t {{.SERVER_IMG}} .`).

#### 4. `.golangci.yml` (`Create`)

*   **Type / Scope**: Static Analysis Configuration (`golangci-lint` v2)
*   **Proposed Changes**: Declare `version: "2"` schema enabling `govet`, `errcheck`, `staticcheck`, `ineffassign`, `gosec`, and `revive` across `./api/...`, `./cmd/...`, and `./internal/...`.

#### 5. `internal/skills/types.go` (`Create`)

*   **Type / Scope**: Core SEP-2640 Domain Model (Go)
*   **Proposed Changes**: Define constants `MaxFilesPerSkill = 512`, `MaxBytesPerSkill = 16 << 20`, `MaxVisitedEntriesPerSkill = 2048`, `MaxDirDepth = 32`, `MaxDescriptionLen = 1024`, 4 coarse Prometheus `QuarantineReason` constants (`invalid_skill`, `limit_exceeded`, `name_collision`, `io_error`), and `AllQuarantineReasons` (slice of those 4 values). Define immutable structs `Catalog` (retaining unexported per-skill `*os.Root` handles keyed by `MountName`, bounded at `<= 50` FDs by `maxSkills`), `SkillEntry` (`MountName`, `Name`, `Description`, `Frontmatter map[string]any`, `URI`, `Resources []ResourceEntry`), `ResourceEntry` (`URI`, `RelPath`, `SHA256`, `Size`, `MIMEType`, `IsText` — no raw `AbsPath`), and `QuarantinedSkill` (`MountName`, `Reason QuarantineReason`, `SubReason string`, `Detail string`). Provide read-only accessors `Catalog.List() []SkillEntry`, `Catalog.GetByURI(uri string) (SkillEntry, bool)`, `Catalog.ResourceByURI(uri string) (ResourceEntry, bool)`, `Catalog.ReadResource(uri string) ([]byte, error)` (reading through the skill's `*os.Root` via `RelPath`, passing `gosec G304`), `Catalog.Quarantined() []QuarantinedSkill`, and `Catalog.Close() error` (closing all retained `*os.Root` handles).

#### 6. `internal/skills/loader.go` (`Create`)

*   **Type / Scope**: Startup Skill Directory Scanner & Quarantine Validator (Go)
*   **Proposed Changes**: Implement `LoadDir(rootDir string) (*Catalog, error)`:
    *   If reading `rootDir` returns `os.ErrNotExist`, return an empty `*Catalog` (0 loaded, 0 quarantined) and `nil` error so 0-skill catalogs can start.
    *   Enumerate entries in `rootDir` sorted by name: quarantine top-level symlinks (`entry.Type()&fs.ModeSymlink != 0`) as `Reason: invalid_skill` (`SubReason: symlink_escape`), ignore other non-directory entries (such as `.DS_Store`), and scan each subdirectory `<mountName>`.
    *   Open `<mountName>` with Go stdlib `os.OpenRoot` (`*os.Root`, eliminating TOCTOU symlink races and `gosec G304`) and walk `root.FS()` via `fs.WalkDir` (closing `*os.Root` immediately if the skill is quarantined; retaining it on `Catalog` only for healthy loaded skills):
        *   Define `dirDepth = strings.Count(relPath, "/")` (`"."` and `"SKILL.md"` = 0, `"a/file"` = 1); enforce `visitedEntries <= 2048`, `dirDepth <= 32`, and `regularFileCount <= 512` (`Reason: limit_exceeded`, `SubReason: max_files_exceeded`), and cumulative `byteCount <= 16 MiB` (`Reason: limit_exceeded`, `SubReason: max_size_exceeded`), counting `SKILL.md` in all budgets.
        *   Reject any symlink or non-regular, non-directory entry: on `d.Type()&fs.ModeSymlink != 0`, call `root.Stat(relPath)` (`err == nil` -> `Reason: invalid_skill`, `SubReason: non_regular_file`; else -> `Reason: invalid_skill`, `SubReason: symlink_escape`). Other non-regular, non-directory entries (sockets, FIFOs, devices) -> `Reason: invalid_skill`, `SubReason: non_regular_file`.
    *   Require `<mountName>/SKILL.md` (`Reason: invalid_skill`, `SubReason: missing_skill_md`) and verify `SKILL.md` passes `IsText`; parse YAML frontmatter anchored at byte 0 with `---` delimiters (supporting `\n` and `\r\n`) via `yaml.v3`. Require non-empty string `name` matching `^[a-z0-9]+(-[a-z0-9]+)*$` with `len(name) <= 64`, non-whitespace string `description` (`strings.TrimSpace(desc) != ""`, rune length `<= 1024`), and `json.Marshal(frontmatter)` success (rejecting `yaml.v3` non-string map keys, `Inf`, and `NaN`), preserving extra frontmatter keys (`Reason: invalid_skill`, `SubReason: invalid_frontmatter`).
    *   Open each regular file via `root.Open(relPath)`, wrap in `io.LimitReader(f, remainingBudget+1)` (rejecting immediately with `limit_exceeded` / `max_size_exceeded` if bytes read exceed remaining budget), hash raw bytes via `io.TeeReader` (`sha256:<64 hex>`), and stream UTF-8 validation via `bufio.Reader.ReadRune()` (setting `IsText = false` on `r == 0 || (r == utf8.RuneError && size == 1)`). In `init()`, check errors on every `mime.AddExtensionType` call (panicking on error to satisfy `errcheck`) for `.md` (`text/markdown`), `.yaml`/`.yml` (`application/yaml`), `.json` (`application/json`), `.txt` (`text/plain`), `.sh` (`text/x-shellscript`), `.py` (`text/x-python`), `.sql` (`application/sql`), `.toml` (`application/toml`), `.xml` (`application/xml`), and `.csv` (`text/csv`). Look up `strings.ToLower(filepath.Ext(name))` via `mime.TypeByExtension`, fall back to `http.DetectContentType` (first 512 bytes), normalize via `mime.ParseMediaType` (stripping parameters such as `; charset=utf-8`), and override `text/*` plus registered text-format `application/*` (`.yaml`/`.yml`/`.json`/`.sql`/`.toml`/`.xml`) to `application/octet-stream` when `IsText == false`.
    *   Build `skill://<name>/<relpath>` URIs by normalizing with `filepath.ToSlash` and percent-encoding each path segment via `url.PathEscape`; include `SKILL.md` in `SkillEntry.Resources`.
    *   Group valid entries by `frontmatter.name`; if `len(group) > 1`, close the colliding skills' `*os.Root` handles and move every directory in the colliding group into `QuarantinedSkills` (`Reason: name_collision`, `SubReason: name_collision`, listing all colliding `<mountName>` values). Sort healthy skills lexicographically by `Name` and `Resources` by `URI`.

#### 7. `internal/skills/loader_test.go` (`Create`)

*   **Type / Scope**: Unit Tests (Go)
*   **Proposed Changes**: Table-driven tests (calling `defer catalog.Close()` on every returned catalog) covering: valid text + binary skill bundle (including `SKILL.md` in `Resources`, `Catalog.ReadResource(uri)` for valid and unknown URIs, custom frontmatter preservation, extension MIME table normalization, and `IsText == false` override on `text/*` and `.yaml`/`.json` files containing NUL bytes); non-existent and empty `rootDir`; non-directory files ignored and top-level symlink quarantined (`invalid_skill` / `symlink_escape`); boundary cases (512 files, 16 MiB, depth 32) and failures (513 files, 16 MiB + 1 byte, > 2,048 empty directories, depth 33); missing `SKILL.md` and binary `SKILL.md`; invalid YAML frontmatter, non-JSON-serializable YAML (`Inf`, `NaN`, integer-keyed maps), `\r\n` delimiters, consecutive hyphens (`foo--bar`), invalid `name`, empty/whitespace-only or >1,024-rune `description`; multi-byte UTF-8 text and NUL-byte binary classification; escaping/dangling symlinks (`symlink_escape`), in-tree symlink and FIFO (`non_regular_file`); two directories declaring identical `frontmatter.name` verifying both are quarantined (`name_collision`) while a third unrelated skill remains loaded in `Catalog`; and lexicographical sorting.

#### 8. `internal/mcpserver/types.go` (`Create`)

*   **Type / Scope**: SEP-2640 Wire Types (Go)
*   **Proposed Changes**: Define custom typed structs compatible with `mcp.AddReceivingCustomMethod` (bypassing `go-sdk/extensions/skills` per [Alternative L](#alternative-l-reusing-go-sdkextensionsskills-directly)):
    *   `SkillsListParams`: embeds `mcp.ParamsBase`; `Cursor string` (`json:"cursor,omitempty"`).
    *   `SkillsListResult`: embeds `mcp.ResultBase`; `ResultType string` (`json:"resultType"`), `Skills []WireSkill` (`json:"skills"`), `NextCursor string` (`json:"nextCursor,omitempty"`), `TTLMs int64` (`json:"ttlMs"`), `CacheScope string` (`json:"cacheScope"`).
    *   `SkillsGetParams`: embeds `mcp.ParamsBase`; `URI string` (`json:"uri"`).
    *   `SkillsGetResult`: embeds `mcp.ResultBase`; `ResultType string` (`json:"resultType"`), `Skill WireSkill` (`json:"skill"`), `TTLMs int64` (`json:"ttlMs"`), `CacheScope string` (`json:"cacheScope"`).
    *   `WireSkill`: `URI string` (`json:"uri"`), `Frontmatter map[string]any` (`json:"frontmatter"`), `Resources []WireResource` (`json:"resources"`).
    *   `WireResource`: `URI string` (`json:"uri"`), `Digest string` (`json:"digest"`), `Size int64` (`json:"size"`).
    Initialize empty `Skills`/`Resources` slices as non-nil `[]`. Define defaults `DefaultPageSize = 25`, `DefaultTTLMs = 60000`, `CacheScopePublic = "public"`.

#### 9. `internal/mcpserver/metrics.go` (`Create`)

*   **Type / Scope**: Shared Prometheus Telemetry Registry (Go)
*   **Proposed Changes**: Define concrete `Metrics` struct registered on a dedicated `*prometheus.Registry` (imported directly by `internal/mcpserver`, `internal/httpserver`, and `cmd/server`):
    *   `mcp_requests_total` (`CounterVec`: `mcp_method`, `jsonrpc_error_code`)
    *   `mcp_request_duration_seconds` (`HistogramVec`: `mcp_method`)
    *   `http_response_bytes` (`Histogram`: buckets `1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 33554432`)
    *   `carton_skills_loaded` (`Gauge`)
    *   `carton_skills_quarantined` (`GaugeVec`: `reason`)
    Expose `NewMetrics() *Metrics`, `Registry() *prometheus.Registry`, `ObserveMCPRequest(method, errCode string, duration time.Duration)`, `ObserveHTTPResponseBytes(n int64)`, and `SetSkillsCounts(loaded int, quarantined map[skills.QuarantineReason]int)` (zero-initializing all 4 `AllQuarantineReasons` series to `0` on startup).

#### 10. `internal/mcpserver/server.go` (`Create`)

*   **Type / Scope**: SEP-2640 MCP Protocol Handler (Go)
*   **Proposed Changes**: Define `LargeReadThresholdBytes = 256 << 10` (256 KiB) and implement `New(catalog *skills.Catalog, opts Options) (*mcp.Server, error)` where `Options` carries `Version string` (default `"dev"`), `MaxConcurrentLargeReads int` (default `2`), `ReadSemaphoreTimeout time.Duration` (default `5 * time.Second`), `PageSize int` (default `25`), `Metrics *Metrics`, and `Logger *slog.Logger`. Construct `mcp.NewServer(&mcp.Implementation{Name: "carton-server", Version: opts.Version}, &mcp.ServerOptions{Capabilities: caps})` with `caps.Resources = &mcp.ResourceCapabilities{}` and `caps.AddExtension("io.modelcontextprotocol/skills", map[string]any{})`.
    *   Attach `s.AddReceivingMiddleware(...)` to record structured logs (`mcp_method`, `skill_name`, `skill_uri` extracted from `skills/get`/`resources/read` params, `jsonrpc_error_code`, `duration_ms`) and call `opts.Metrics.ObserveMCPRequest(...)`, clamping `mcp_method` to an allowlist (`initialize`, `notifications/initialized`, `notifications/cancelled`, `skills/list`, `skills/get`, `resources/read`, `resources/list`, `resources/templates/list`, `ping`, else `"unknown"`) and extracting error codes via `errors.As(err, &rpcErr)` (`*jsonrpc.Error`, formatting non-`jsonrpc.Error` failures as `"-32603"` and nil error as `"none"`).
    *   Register `skills/list` via `mcp.AddReceivingCustomMethod`: decode `base64.RawURLEncoding` decimal offset cursor (returning `&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, ...}` `-32602` on malformed or negative cursor; returning empty `skills: []` with no `nextCursor` when `offset >= len(skills)`), slice sorted catalog by `PageSize`, populate `nextCursor` when more entries remain, set `resultType: "complete"`, `ttlMs: 60000`, `cacheScope: "public"`.
    *   Register `skills/get` via `mcp.AddReceivingCustomMethod`: validate non-empty `params.URI`, look up via `catalog.GetByURI(uri)`, returning `&jsonrpc.Error{Code: -32602, ...}` if invalid, absent, or quarantined.
    *   Register `resources/read` via `s.AddResourceTemplate(&mcp.ResourceTemplate{Name: "skill-resource", URITemplate: "skill://{name}/{+path}"}, handler)` (keeping `resources/list` empty): resolve `uri` via `catalog.ResourceByURI(uri)` (returning `mcp.ResourceNotFoundError(uri)` if absent). When `entry.Size > LargeReadThresholdBytes`, acquire a slot from `make(chan struct{}, opts.MaxConcurrentLargeReads)` bounded by `opts.ReadSemaphoreTimeout` (returning `&jsonrpc.Error{Code: -32000, Message: "server busy"}` on timeout/cancellation); reads `<= 256 KiB` bypass the large-read semaphore so small `SKILL.md` reads never queue behind 16 MiB binary downloads. Read file bytes via `catalog.ReadResource(uri)` (through `*os.Root`, without re-hashing), returning raw UTF-8 `Text` (including frontmatter for `SKILL.md`) or `Blob` for binary assets with `MIMEType`.

#### 11. `internal/mcpserver/server_test.go` (`Create`)

*   **Type / Scope**: Unit & SEP-2640 Conformance Tests (Go)
*   **Proposed Changes**: Use `mcp.NewInMemoryTransports()` to test: `initialize` capability advertisement (`resources` + `extensions["io.modelcontextprotocol/skills"]`) and `notifications/initialized` recording `mcp_method="notifications/initialized"` (not `"unknown"`); `resources/list` returning empty list and `resources/templates/list` listing `skill-resource`; `skills/list` empty catalog (`skills: []`, non-null), single-page and multi-page `base64.RawURLEncoding` cursor traversal (page size 25), invalid/negative cursor (`-32602`), out-of-range cursor returning empty page, `sha256:<64 hex>` digests and sizes; `skills/get` valid URI, unknown URI (`-32602`), and quarantined skill URI (`-32602`); `resources/read` for `SKILL.md` (raw text with frontmatter), binary file (`Blob`), path-traversal URI (`skill://foo/../../etc/passwd` -> `-32602`), large-read (`> 256 KiB`) semaphore saturation timeout (`-32000`) while small (`<= 256 KiB`) reads proceed without blocking, and `Metrics` allowlist clamping unrecognized methods to `"unknown"`.

#### 12. `internal/httpserver/server.go` (`Create`)

*   **Type / Scope**: HTTP Transport, Guardrails & Admin Listener (Go)
*   **Proposed Changes**: Provide two separate constructors matching startup lifecycle ordering:
    *   `NewAdminServer(addr string, m *mcpserver.Metrics) *AdminServer`: Exposes `ListenAndServe() error`, `Shutdown(ctx context.Context) error`, and `SetReady(bool)`. Serves `GET /healthz` (`200 OK`), `GET /readyz` (`503` until `SetReady(true)` is called; `SetReady(false)` flips back to `503` on shutdown), and `GET /metrics` (`promhttp.HandlerFor(m.Registry(), ...)`), with explicit HTTP timeouts (`ReadHeaderTimeout: 5s`, `ReadTimeout: 15s`, `WriteTimeout: 15s`, `IdleTimeout: 60s`, satisfying `gosec G112`).
    *   `NewMCPServer(addr string, mcpSrv *mcp.Server, cfg MCPConfig, m *mcpserver.Metrics, logger *slog.Logger) *http.Server` (`MCPConfig{MaxInFlight int}`, default `16`): Mounts `mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20})` at `"/mcp"` on `http.ServeMux` (`go-sdk` enforces the 1 MiB request-body cap and returns `405 Method Not Allowed` on `GET`/`DELETE`), wrapped in outermost-to-innermost middleware:
        1.  Transport access logger with counting `ResponseWriter` (initializing `status = http.StatusOK`, implementing `Unwrap() http.ResponseWriter`, recording `http_status`, `duration_ms`, `response_bytes`, `user_agent`, and calling `m.ObserveHTTPResponseBytes(n)` for all requests including `403`/`405`/`413`/`503`; never logging payload bodies).
        2.  `Origin` header validator: rejects any request with `r.Header.Get("Origin") != ""` with `403 Forbidden`.
        3.  In-flight HTTP concurrency semaphore (`make(chan struct{}, cfg.MaxInFlight)`): non-blocking acquire spanning full SDK serialization and socket write; returns `503 Service Unavailable` with `Retry-After: 1` when saturated.
        Apply timeouts: `ReadHeaderTimeout: 5s`, `ReadTimeout: 30s`, `WriteTimeout: 60s`, `IdleTimeout: 120s`.

#### 13. `internal/httpserver/server_test.go` (`Create`)

*   **Type / Scope**: HTTP Transport & Guardrail Tests (Go)
*   **Proposed Changes**: Test stateless `POST /mcp` JSON-RPC flow across independent requests without `Mcp-Session-Id` (`application/json` response); verify `GET /mcp` and `DELETE /mcp` return `405`; verify non-empty `Origin` header returns `403 Forbidden` while absent `Origin` succeeds; verify >1 MiB `POST /mcp` request body is rejected via `MaxRequestBodyBytes`; verify in-flight HTTP concurrency semaphore saturation returns `503` + `Retry-After: 1` (and that rejections are logged); verify `/readyz` returns `503` before `SetReady(true)`, `200` after, and `503` again after `SetReady(false)`; verify `/metrics` exports bounded metrics (`carton_skills_loaded`, `carton_skills_quarantined`, `http_response_bytes`); verify `/metrics` returns `404` on the `:8080` MCP listener.

#### 14. `cmd/server/main.go` (`Create`)

*   **Type / Scope**: MCP Server Binary Entrypoint (Go)
*   **Proposed Changes**: Declare build-time `var version = "dev"` (injectable via `-ldflags`). Parse and validate CLI flags (`--skills-dir=/skills`, `--mcp-addr=:8080`, `--admin-addr=:9090`, `--max-in-flight=16`, `--max-concurrent-large-reads=2`, `--log-level=info`; accept `{debug, info, warn, error}` case-insensitively and exit `2` on `<= 0` limits or invalid `--log-level`). Startup sequence:
    *   Configure `log/slog` JSON handler and `metrics := mcpserver.NewMetrics()`.
    *   Start `adminSrv := httpserver.NewAdminServer(...)` immediately (`/readyz` returns `503`); on unexpected `ListenAndServe` error (excluding `http.ErrServerClosed`), log `ERROR` and exit with code `1`.
    *   Run `catalog, err := skills.LoadDir(skillsDir)`; on non-nil error, log `ERROR` and exit with code `1`; otherwise `defer catalog.Close()`. Call `metrics.SetSkillsCounts(...)` (zero-initializing all 4 coarse reason labels), log each loaded skill (`mount_name`, `skill_name`) at `INFO` level for operator correlation, and log each quarantined skill (`mount_name`, `reason`, `sub_reason`, `detail`) at `ERROR` level.
    *   Construct `mcpserver.New` and `httpserver.NewMCPServer`; bind `ln, err := net.Listen("tcp", mcpAddr)` (log `ERROR` and exit with code `1` on bind failure) **before** calling `adminSrv.SetReady(true)` (only when `len(catalog.Quarantined()) == 0`, leaving `/readyz` at `503` on any quarantine).
    *   Serve `mcpSrv.Serve(ln)` (log `ERROR` and exit with code `1` on non-`http.ErrServerClosed` errors); on `SIGINT`/`SIGTERM`, call `adminSrv.SetReady(false)`, drain `:8080` (15s timeout), then shut down `:9090` (5s timeout).
    *   `validate` subcommand (`carton-server validate --skills-dir=/skills --report-file=/dev/termination-log`): run `skills.LoadDir` once, log loaded and quarantined skills like the server, close the catalog, and write `validation.Encode(report)` to `--report-file` (loaded skills with their `frontmatter.name`, quarantined mounts with reason and detail). It is the entrypoint of the operator's [skill validation `Job`s](#d-pre-mount-skill-validation). Exit `0` when indexing succeeds (quarantine included), `1` when `LoadDir` fails (report `error` set) or the report cannot be written, `2` on flag errors.

#### 15. `api/v1alpha1/groupversion_info.go` (`Create`)

*   **Type / Scope**: Kubernetes API Group Registration (Go)
*   **Proposed Changes**: Declare `GroupVersion = schema.GroupVersion{Group: "mcp.kraftr.tech", Version: "v1alpha1"}`, `SchemeBuilder`, and `AddToScheme` with `+kubebuilder:object:generate=true` and `+groupName=mcp.kraftr.tech`.

#### 16. `api/v1alpha1/skill_types.go` (`Create`)

*   **Type / Scope**: `Skill` CRD Go Types & Schema Markers (Go)
*   **Proposed Changes**: Define `Skill`, `SkillList`, `SkillSpec` (`Versions []SkillVersion`, `ImagePullSecrets`), and `SkillVersion` (`Version string`, `Image string`) — no `ImagePullPolicy` in MVP v1. `SkillStatus` (`+kubebuilder:subresource:status`) holds `ObservedGeneration`, `Versions []SkillVersionStatus` (`+listType=map`, `+listMapKey=version`; `Version`, `Image`, `State` enum `Pending;Validated;Invalid`, `SkillName`, `Reason`, `Message`, `Validator`, `LastValidated`) and `Validated` (`"<Validated>/<spec versions>"`), printed as the `VALIDATED` column. Omit `omitempty` on required fields (`Skill.Spec`, `Versions`, `Version`, `Image`). Attach Kubebuilder markers:
    *   `+listType=map`, `+listMapKey=version`, `+kubebuilder:validation:MinItems=1`, `+kubebuilder:validation:MaxItems=50` on `Versions`.
    *   Per-item `O(1)` CEL transition rule on `SkillVersion` (valid because `Versions` is map-keyed by `version`, staying well within Kubernetes's AOT CEL cost budget): `+kubebuilder:validation:XValidation:rule="self.image == oldSelf.image",message="Published skill versions cannot be mutated in place; create a new version instead"`.
    *   `+kubebuilder:validation:Pattern="^[^\\s@]+@sha256:[a-f0-9]{64}$"`, `+kubebuilder:validation:MaxLength=512` on `SkillVersion.Image`, and `+kubebuilder:validation:MinLength=1`, `+kubebuilder:validation:MaxLength=64`, `+kubebuilder:validation:Pattern="^[a-zA-Z0-9._+-]{1,64}$"` on `SkillVersion.Version`.

#### 17. `api/v1alpha1/skillcatalog_types.go` (`Create`)

*   **Type / Scope**: `SkillCatalog` CRD Go Types & Schema Markers (Go)
*   **Proposed Changes**:
    *   Root marker on `SkillCatalog`: `+kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$')",message="SkillCatalog name must be an RFC 1035 DNS label (max 63 chars)"` and `+kubebuilder:subresource:status`. Keep `SkillCatalog.Spec` optional with `+kubebuilder:default={}`.
    *   `SkillCatalogSpec`: `Replicas *int32` (default `1`, min `0`), `MaxSkills *int32` (default `25`, min `1`, max `50`), `ImagePullSecrets []corev1.LocalObjectReference`, `Server *ServerConfig` (`Resources corev1.ResourceRequirements` only — no `Image` or `LogLevel`).
    *   `SkillCatalogStatus`: `ObservedGeneration int64`, `Endpoint string`, `ReadyReplicas int32`, `BoundSkillCount int32`, `BoundSkills []BoundSkillStatus` (`+listType=map`, `+listMapKey=name`), `Conditions []metav1.Condition` (`+listType=map`, `+listMapKey=type`). `BoundSkillStatus` has `Name`, `Version`, `SourceBinding`, `ImageReference`, `MountPath`, and `SkillName` (the validated `frontmatter.name`).
    *   `+kubebuilder:printcolumn`: `ENDPOINT` (`.status.endpoint`), `BOUND` (`.status.boundSkillCount`), `READY` (`.status.conditions[?(@.type=="Ready")].status`), `PROGRESSING` (`.status.conditions[?(@.type=="Progressing")].reason`), `HEALTH` (`.status.conditions[?(@.type=="Degraded")].reason`), `AGE` (`.metadata.creationTimestamp`).

#### 18. `api/v1alpha1/skillbinding_types.go` (`Create`)

*   **Type / Scope**: `SkillBinding` CRD Go Types & Schema Markers (Go)
*   **Proposed Changes**:
    *   Omit `omitempty` on required fields (`SkillBinding.Spec`, `SkillRef`, `CatalogRefs`, `Name`, `Version`).
    *   `SkillBindingSpec`: `SkillRef SkillReference` (`+kubebuilder:validation:XValidation:rule="self.name == oldSelf.name",message="skillRef.name is immutable"`), `CatalogRefs []CatalogReference` (`+listType=map`, `+listMapKey=name`, `MinItems=1`, `MaxItems=50`).
    *   `SkillReference`: `Name string` (`MinLength=1, MaxLength=253`), `Version string` (`MinLength=1, MaxLength=64, Pattern="^[a-zA-Z0-9._+-]{1,64}$"`). `CatalogReference`: `Name string` (`MinLength=1, MaxLength=253`).
    *   `SkillBindingStatus`: `ObservedGeneration int64`, `BoundTargets string`, `Conditions []metav1.Condition` (`+listType=map`, `+listMapKey=type`), `CatalogStatuses []CatalogBindingStatus` (`+listType=map`, `+listMapKey=name`). `CatalogBindingStatus`: `Name`, `State`, `Reason`, `Message`.
    *   Markers: `+kubebuilder:selectablefield:JSONPath=.spec.skillRef.name`, `+kubebuilder:selectablefield:JSONPath=.spec.skillRef.version`, `+kubebuilder:subresource:status`, and `+kubebuilder:printcolumn` (`SKILL`: `.spec.skillRef.name`, `VERSION`: `.spec.skillRef.version`, `TARGETS`: `.status.boundTargets`, `READY`: `.status.conditions[?(@.type=="Ready")].status`, `AGE`: `.metadata.creationTimestamp`).

#### 19. Generated DeepCopy & CRD YAML Manifests (`Create` — Generated)

*   **Type / Scope**: Generated Code & CRDs (`task generate manifests`)
*   **Proposed Changes**: Generated files:
    *   `api/v1alpha1/zz_generated.deepcopy.go`
    *   `config/crd/bases/mcp.kraftr.tech_skills.yaml`
    *   `config/crd/bases/mcp.kraftr.tech_skillcatalogs.yaml`
    *   `config/crd/bases/mcp.kraftr.tech_skillbindings.yaml`

#### 20. `internal/controller/resolver.go` (`Create`)

*   **Type / Scope**: Pure Deterministic Binding Resolver (Go)
*   **Proposed Changes**: Define `DefaultMaxSkills = 25`, `ResolutionResult` (`Accepted []ResolvedSkill`, `Conflicts []ConflictDetail`, `Overflowed []OverflowDetail`, `MissingSkills []string`, `MissingVersions []string`), `ResolvedSkill` (`SkillName`, `Version`, `SourceBinding`, `ImageReference`, `MountPath`), `ConflictDetail` (`BindingName`, `SkillName`, `RequestedVersion`, `WinningVersion`, `WinningBinding`), and `OverflowDetail` (`BindingName`, `SkillName`). Implement `ResolveForCatalog(catalog *v1alpha1.SkillCatalog, bindings []v1alpha1.SkillBinding, skillsByName map[string]*v1alpha1.Skill) ResolutionResult` and `VolumeNameForSkill(crName string) string` (`"skill-" + sha256Hex(crName)[:12]`):
    *   Filter `bindings` to those referencing `catalog.Name`, default `maxSkills = DefaultMaxSkills` when `catalog.Spec.MaxSkills == nil`, and sort bindings by `(CreationTimestamp, binding.Name)`.
    *   Skip missing `Skill`/`version` (recording in `MissingSkills`/`MissingVersions` so `SkillCatalogReconciler` marks `Degraded=True` / `UnresolvedBindings`), then bindings failing the [pull credential gate](#skill-registry-credentials) (`CredentialIssues`) and bindings without a `Validated` result for the version's current digest (`ValidationFor`; `AwaitingValidation` or `Invalid`). Deduplicate `(skillName, version)` preserving earliest `SourceBinding`, record `VersionConflict` on conflicting versions for the same `skillName`, record `NameCollisions` when a validated `frontmatter.name` is already claimed by an earlier accepted binding of another Skill, and record `MaxSkillsExceeded` once `len(Accepted) == maxSkills`. `ResolvedSkill.FrontmatterName` carries the validated name.
    *   Sort `Accepted` lexicographically by `SkillName`.

#### 21. `internal/controller/resolver_test.go` (`Create`)

*   **Type / Scope**: Unit Tests (Go)
*   **Proposed Changes**: Verify idempotent union deduplication; `VersionConflict` preserving first-ordered `(CreationTimestamp, binding.Name)` version and `SourceBinding` regardless of input slice order; `MaxSkillsExceeded` tie-breaking (including same-second timestamps); nil `MaxSkills` defaulting to `25`; `SkillNotFound` and `VersionNotFound` recording; the validation gate (`Pending`, `Invalid`, and results recorded for another digest) claiming neither the Skill nor capacity; `frontmatter.name` collisions keeping the first-ordered binding; lexicographical volume ordering; and `VolumeNameForSkill` DNS-1123 label compliance for 253-character CR names.

#### 22. `internal/controller/skillcatalog_controller.go` (`Create`)

*   **Type / Scope**: `SkillCatalog` Controller Reconciler (Go)
*   **Proposed Changes**:
    *   **RBAC Markers**: `+kubebuilder:rbac` for `mcp.kraftr.tech` (`skills;skillbindings;skillcatalogs` `verbs=get;list;watch`; `skillcatalogs/status` `verbs=get;update;patch`), `apps` (`deployments` `verbs=get;list;watch;create;update;patch;delete`), `core` (`services` `verbs=get;list;watch;create;update;patch;delete`; `secrets` `verbs=get;list;watch`), and `events.k8s.io` (`events` `verbs=create;patch`). (Leader election leases remain scoped to `config/rbac/leader_election_role.yaml`.)
    *   **Watches**: `For(&v1alpha1.SkillCatalog{})`, `Owns(&appsv1.Deployment{})`, `Owns(&corev1.Service{})`, `Watches(&v1alpha1.SkillBinding{}, ...)` with custom `handler.Funcs` whose `UpdateFunc` enqueues the union of `oldObj.Spec.CatalogRefs` and `newObj.Spec.CatalogRefs` (+ `Create`/`Delete`/`Generic`) guarded by `predicate.GenerationChangedPredicate{}`, and `Watches(&v1alpha1.Skill{}, ...)` listing namespace `SkillBinding`s from the informer cache (`client.InNamespace(obj.GetNamespace())`) and enqueuing all target `CatalogRefs` (deduplicated) for bindings where `b.Spec.SkillRef.Name == obj.GetName()`, guarded by `skillSpecOrValidationChanged()` (generation or `status.versions` changes), and `Watches(&corev1.Secret{}, ...)` mapped to catalogs bound to Skills referencing the Secret.
    *   **Deployment Reconciliation (`<catalog.Name>`, `CreateOrUpdate` + `SetControllerReference`)**:
        *   `Replicas`: copy `catalog.Spec.Replicas` (default `1` when nil).
        *   Labels & selector: metadata labels `app.kubernetes.io/name: carton-server, app.kubernetes.io/instance: <catalog.Name>, app.kubernetes.io/managed-by: carton-operator`; immutable Pod selector `app.kubernetes.io/name: carton-server, app.kubernetes.io/instance: <catalog.Name>`.
        *   Rollout & termination: `strategy.rollingUpdate: {maxUnavailable: 0, maxSurge: 1}`, `progressDeadlineSeconds: 120`, `terminationGracePeriodSeconds: 30`, container `lifecycle.preStop.sleep: {seconds: 5}`.
        *   Security: `automountServiceAccountToken: false`; Pod `SecurityContext` (`runAsNonRoot: true`, `runAsUser: 65532`, `runAsGroup: 65532`, `seccompProfile: {type: RuntimeDefault}`); container `carton-server` `SecurityContext` (`allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `capabilities: {drop: ["ALL"]}`).
        *   Image, flags & resources: container image = `r.ServerImage`, CLI flags `--skills-dir=/skills`, `--mcp-addr=:8080`, `--admin-addr=:9090`, `--log-level=<r.ServerLogLevel>`. Default resources (`requests: 64Mi/50m`, `limits: 512Mi/500m`) are fully replaced if `catalog.Spec.Server != nil` and either `Requests` or `Limits` is non-empty. Attach `imagePullSecrets`.
        *   Ports & probes: `8080` (`mcp`), `9090` (`admin`); `livenessProbe` (`/healthz` `:9090`, delay 5s, period 10s, timeout 2s, failure 3); `readinessProbe` (`/readyz` `:9090`, delay 2s, period 5s, timeout 2s, failure 3); **no `startupProbe`**.
        *   Volumes: sorted read-only `corev1.ImageVolumeSource{Reference: s.ImageReference, PullPolicy: corev1.PullIfNotPresent}` mounted at `/skills/<skill-name>`.
        *   No init containers: content is validated before mounting by the `SkillReconciler` (see #23a). The reconciler removes the `validate-skills` init container and `mcp.kraftr.tech/skills-checksum` annotation written by earlier operator versions.
    *   **Service Reconciliation**: `ClusterIP` `Service` named `<catalog.Name>` with metadata label `app.kubernetes.io/managed-by: carton-operator`, targeting selector labels on port `8080` (`mcp`) only.
    *   **Status & Events**: Clone `newStatus := catalog.Status.DeepCopy()` and mutate `Conditions` via `apimeta.SetStatusCondition` (preserving `LastTransitionTime`). Compute `observedGeneration`, `endpoint` (`http://<name>.<namespace>.svc.cluster.local:8080/mcp`), `readyReplicas`, `boundSkillCount`, `boundSkills` (with `sourceBinding`), `Ready` (`True/Available` when `desired > 0 && deploy.Status.ObservedGeneration == deploy.Generation && deploy.Status.UpdatedReplicas == desired && deploy.Status.ReadyReplicas >= desired`, `True/ScaledToZero` when `desired == 0 && deploy.Status.ReadyReplicas == 0`, else `False/Progressing`), `Progressing` (`False/RolloutStalled` on Deployment `ProgressDeadlineExceeded`, `True/RolloutInProgress` when `deploy.Status.ObservedGeneration < deploy.Generation` or `!(UpdatedReplicas == desired && Replicas == desired && AvailableReplicas >= desired)`, `True/AwaitingValidation` when the rollout is complete but `len(res.AwaitingValidation) > 0`, else `False/Complete`), and `Degraded` (`True` precedence: `RolloutStalled` when Deployment `Progressing=False/ProgressDeadlineExceeded` > `InvalidSkill` > `NameCollision` > `VersionConflict` > `MaxSkillsExceeded` > `UnresolvedBindings` when `len(res.MissingSkills) > 0 || len(res.MissingVersions) > 0` > `MissingPullCredentials`, with aggregated message; else `False/Nominal`). `boundSkills[].skillName` is the validated `frontmatter.name`. Call `r.Status().Update` only when `!apiequality.Semantic.DeepEqual(oldStatus, newStatus)`. Emit `events.k8s.io/v1` `Eventf(catalog, nil, corev1.EventTypeWarning, reason, "Reconcile", "%s", msg)` only when `Degraded` transitions to `True` or its `Reason`/`Message` changes.

#### 23. `internal/controller/skillbinding_controller.go` (`Create`)

*   **Type / Scope**: `SkillBinding` Status Reconciler (Go)
*   **Proposed Changes**:
    *   **RBAC Markers**: `+kubebuilder:rbac` for `mcp.kraftr.tech` (`skillbindings;skills;skillcatalogs` `verbs=get;list;watch`; `skillbindings/status` `verbs=get;update;patch`) and `events.k8s.io` (`events` `verbs=create;patch`).
    *   **Watches**: `For(&v1alpha1.SkillBinding{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`, `Watches(&v1alpha1.Skill{}, ..., builder.WithPredicates(skillSpecOrValidationChanged()))` listing namespace `SkillBinding`s from the informer cache and matching `b.Spec.SkillRef.Name == obj.GetName()`, and `Watches(&v1alpha1.SkillCatalog{}, ...)` listing namespace `SkillBinding`s referencing `obj.GetName()` with a `predicate.Funcs` returning `true` on `Create`/`Delete` and on `Update` only when `!apiequality.Semantic.DeepEqual(old.Spec.MaxSkills, new.Spec.MaxSkills) || !apiequality.Semantic.DeepEqual(old.Status.BoundSkills, new.Status.BoundSkills) || old.Status.BoundSkillCount != new.Status.BoundSkillCount` (ignoring `readyReplicas`-only ticks).
    *   **Projection (no `ResolveForCatalog` call)**: Sort `catalogStatuses` by `catalogRef.Name` and evaluate each target in order:
        1.  `Skill` missing -> `SkillNotFound` (`MissingSkill`).
        2.  `version` absent -> `VersionNotFound` (`MissingVersion`).
        3.  `Skill.spec.imagePullSecrets` set but none covers the version's registry -> `MissingPullCredentials` (`PullSecretMismatch`).
        4.  No applicable result or `Pending` on `Skill.status.versions[]` -> `AwaitingValidation` (`ValidationPending`, with the validator's progress message); `Invalid` -> `InvalidSkill` (the validator's reason and message).
        5.  `SkillCatalog` missing -> `CatalogNotFound` (`MissingCatalog`).
        6.  Another Skill's `boundSkills` entry has the same `skillName` (`frontmatter.name`) -> `NameCollision` (`FrontmatterNameTaken`, naming the winning Skill and `sourceBinding`).
        7.  `boundSkills` matches `name` + `version` -> `Bound` (`Mounted`).
        8.  `boundSkills` matches `name` at different `version`: if `entry.SourceBinding != binding.Name` -> `VersionConflict` (`ConflictingVersionBound`, citing `sourceBinding`); if `entry.SourceBinding == binding.Name` -> `Pending` (`AwaitingCatalogReconcile`).
        9.  `boundSkillCount >= maxSkills` (defaulting nil `catalog.Spec.MaxSkills` to `DefaultMaxSkills`) without `name` -> `MaxSkillsExceeded` (`CatalogCapacityReached`).
        10. Otherwise -> `Pending` (`AwaitingCatalogReconcile`).
    *   **Status & Events**: Clone `newStatus := binding.Status.DeepCopy()`, update `Conditions` via `apimeta.SetStatusCondition`, set `observedGeneration`, `boundTargets` (`"<bound>/<total>"`), and `Ready` precedence (`bound == total` -> `True/AllBound`; else if `bound > 0` -> `False/PartialBinding`; else if any target `Pending` -> `False/Pending`; else -> `False/Unbound`). Update status only on `!apiequality.Semantic.DeepEqual(oldStatus, newStatus)`. Diff `oldStatus.CatalogStatuses` vs. `newStatus.CatalogStatuses` by target `Name`, emitting `events.k8s.io/v1` `Eventf(binding, nil, eventType, reason, "Bind", "%s", msg)` (`Normal` on `Bound`, `Warning` on error states; suppressing `Pending`) only when a target's `(State, Reason, Message)` changes.

#### 23a. `internal/controller/skill_controller.go`, `validation_job.go` and `internal/validation` (`Create`)

*   **Type / Scope**: `Skill` Validation Reconciler, Validation `Job` Builder and Report Contract (Go)
*   **Proposed Changes**:
    *   **`internal/validation`**: `Report` (`v`, `loaded`, `skills[]{mount, name}`, `quarantined[]{mount, reason, detail}`, `quarantinedCount`, `error`) with `Encode` (bounded to `4096` bytes by truncating details to `512` bytes and the error to `1024` bytes, then dropping trailing quarantine entries, then trailing skills, while keeping the totals) and `Decode` (rejects unknown versions). It is the only contract between `carton-server validate` and the operator.
    *   **RBAC Markers**: `mcp.kraftr.tech` (`skills;skillbindings` `verbs=get;list;watch`; `skills/status` `verbs=get;update;patch`), `batch` (`jobs` `verbs=get;list;watch;create;delete`), `core` (`pods` `verbs=get;list;watch`; `secrets` `verbs=get;list;watch`), `events.k8s.io` (`events` `verbs=create;patch`).
    *   **Watches**: `For(&v1alpha1.Skill{}, GenerationChangedPredicate)`, `Owns(&batchv1.Job{})`, `SkillBinding` (generation changes) mapped to `spec.skillRef.name`, `Pod` mapped by the `mcp.kraftr.tech/skill` label, and `Secret` mapped to Skills referencing it.
    *   **Reconcile**: For each `spec.versions[]` entry that needs validation (see [Pre-Mount Skill Validation](#d-pre-mount-skill-validation)), referenced versions first, apply the pull credential gate (`Pending`/`MissingPullCredentials` without a Job on failure), create (while fewer than `maxConcurrentValidations = 3` Jobs run, else `Pending`/`ValidationQueued`) or find the Job `validationJobName(skill, version, image, ServerImage)` (`<skill[:40]>-validate-<10 hex of SHA-256>`), list its pods by `batch.kubernetes.io/job-name`, and `concludeValidation(job, pods)`. Write `status` (sorted by version, `validated` summary) only when it changed, then emit one `Normal`/`Warning` event per new result and delete Jobs no longer needed (background propagation).
    *   **Job spec** (`buildValidationJob`): owner `Skill`; labels `app.kubernetes.io/managed-by: carton-operator`, `app.kubernetes.io/name: carton-server`, `mcp.kraftr.tech/skill` on Job and pod; annotations recording version, image and validator; `backoffLimit: 2`, `activeDeadlineSeconds: 300`, `ttlSecondsAfterFinished: 600`, `restartPolicy: Never`, `podFailurePolicy` ignoring `DisruptionTarget`; the catalog pod hardening; only the Skill's `imagePullSecrets`; one read-only `ImageVolumeSource` (`IfNotPresent`) at `/skills/<skill>`; container `validate` (`r.ServerImage`, `validate --skills-dir=/skills`, `terminationMessagePolicy: File`, requests `50m`/`64Mi`, limits `500m`/`256Mi`).
    *   **Outcome mapping** (`concludeValidation`): the first decodable report wins whatever the exit code (`error` -> `ValidationError`; quarantine `invalid_skill` -> `InvalidSkill`, `limit_exceeded` -> `LimitExceeded`, other -> `ValidationError`; zero skills -> `InvalidSkill`; one skill whose name matches `^[a-z0-9]+(-[a-z0-9]+)*$` and is at most 64 characters -> `Validated`, otherwise `ValidationError`). Without a report, a `Failed` Job on `DeadlineExceeded` with no terminated container is `ValidationNotScheduled` when no pod exists or none was scheduled (no node, no container status, `PodScheduled=False`), else `ImagePullFailed`; other failures are `ValidationError`; otherwise the version stays `Pending` (`ValidationRunning`) with the container waiting reason as message.
    *   **Tests**: unit tests for the Job name, Job spec, outcome mapping and revalidation rules (`validation_test.go`); an `envtest` test with a simulated kubelet creating the Job pod and its terminated `validate` container (`validation_integration_test.go`).

#### 24. `internal/controller/suite_test.go` (`Create`, `//go:build integration`)

*   **Type / Scope**: `envtest` Kubernetes Integration Tests (Go)
*   **Proposed Changes**: Guard with `//go:build integration` using `testing.T` + `TestMain` booting `envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}}` (appending `env.ControlPlane.GetAPIServer().Configure().Append("feature-gates", "ImageVolume=true")` when `ENVTEST_K8S_VERSION` is overridden to `1.33.x`–`1.35.x`), starting the `controller-runtime` Manager with `Metrics: metricsserver.Options{BindAddress: "0"}`, `HealthProbeBindAddress: "0"`, and the three reconcilers, plus a background fake validator that plays kubelet for validation `Job`s (envtest runs no Job controller), and isolating each test in a unique namespace. Manually patch `Deployment.status.observedGeneration`, `updatedReplicas`, and `readyReplicas` when asserting `SkillCatalog` `Ready=True/Available`, and assert controller `OwnerReferences` and `app.kubernetes.io/managed-by: carton-operator` on `Deployment`/`Service`. Verify:
    *   CRD installation succeeds within Kubernetes's AOT CEL cost budget, and OpenAPI/CEL rejects mutable tag (`:latest`), whitespace in `image`, invalid `version` chars (on both `Skill` and `SkillBinding`), `maxSkills > 50`, duplicate `catalogRefs`, non-RFC-1035 `SkillCatalog.metadata.name` (dots / >63 chars / leading digit), single-step in-place `image` mutation, and `skillRef.name` mutation.
    *   Native `selectableFields` queries (`spec.skillRef.name` and `spec.skillRef.name,spec.skillRef.version`).
    *   Controller reconciliation of `Skill`, `SkillCatalog` (including 0-skill catalog, `replicas: 0` `ScaledToZero`, `Deployment.Spec.Replicas`, `ImageVolumeSource` + `IfNotPresent`, `maxUnavailable: 0`, `progressDeadlineSeconds: 120`, `preStop.sleep`, no `startupProbe`, concrete `SecurityContext`, `spec.server.resources` override, `:9090` probes, `ClusterIP` `Service` `:8080` only), and `SkillBinding` (`status.boundTargets`, `Ready` precedence).
    *   In-place `skillRef.version` upgrade (verifying `Pending` -> `Bound` with zero transient self-`VersionConflict`), `catalogRef` removal unmounting the volume, sibling binding deletion transitioning a peer from `VersionConflict` -> `Bound`, duplicate `SkillBinding` idempotent union, `SkillNotFound`/`VersionNotFound`/`CatalogNotFound`/`MaxSkillsExceeded`, `UnresolvedBindings`, `RolloutStalled` (patching Deployment `Progressing=False/ProgressDeadlineExceeded`), `Degraded` precedence (`RolloutStalled > VersionConflict > MaxSkillsExceeded > UnresolvedBindings`), validation gating (`Validated`/`Invalid` results on `Skill.status`, `InvalidSkill` and `NameCollision` bindings, Job cleanup, collision resolved by moving to another version), and CR deletion without finalizer deadlocks.

#### 25. `cmd/operator/main.go` (`Create`)

*   **Type / Scope**: Operator Binary Entrypoint (Go)
*   **Proposed Changes**: Configure `controller-runtime` Manager with CLI flags (`--metrics-bind-address=:8080`, `--health-probe-bind-address=:8081`, `--leader-elect=false`, `--server-image` required; exit non-zero on startup if empty, `--server-log-level=info` validated against `{debug, info, warn, error}` case-insensitively, exit `2` if invalid), `LeaderElectionID: "carton.mcp.kraftr.tech"`, `clientgoscheme.AddToScheme(scheme)` + `mcpv1alpha1.AddToScheme(scheme)`, `Cache: cache.Options{ByObject: ...}` filtering `&appsv1.Deployment{}`, `&corev1.Service{}`, `&batchv1.Job{}` and `&corev1.Pod{}` by label `app.kubernetes.io/managed-by=carton-operator` and `&corev1.Secret{}` by `mcp.kraftr.tech/skill-pull-secret=true`, `mgr.GetEventRecorder("carton-operator")`, `SkillCatalogReconciler`, `SkillReconciler` (`ServerImage` from `--server-image`), `SkillBindingReconciler`, `/healthz` and `/readyz`, and signal-aware shutdown.

#### 26. `Dockerfile.operator` and `Dockerfile.server` (`Create`)

*   **Type / Scope**: Multi-Arch Container Build Definitions
*   **Proposed Changes**: Multi-stage Dockerfiles (`golang:1.27` builder with `ARG TARGETOS TARGETARCH` and `CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH` -> `gcr.io/distroless/static:nonroot`, user `65532:65532`) producing static-binary images with `ENTRYPOINT ["/carton-operator"]` and `ENTRYPOINT ["/carton-server"]`. `Dockerfile.server` additionally creates an empty `/skills` directory owned by `65532:65532` and copies it into the distroless image so `/skills` exists as a readable mount root in the read-only root filesystem rather than relying on `LoadDir`'s missing-directory fallback.

#### 27. Kustomize Base & Sample Manifests (`Create`)

*   **Type / Scope**: Kubebuilder Kustomize Base & Sample Manifests
*   **Proposed Changes**: Create Kustomize base and sample manifests (operator namespace `carton-system`; omitting unused webhook/certmanager/metrics-auth overlays in v1):
    *   `config/default/kustomization.yaml` (composes `../crd`, `../rbac`, `../manager` without Kubebuilder's removed metrics-service/patch refs)
    *   `config/crd/kustomization.yaml` and `config/crd/kustomizeconfig.yaml`
    *   `config/rbac/kustomization.yaml`
    *   `config/rbac/service_account.yaml`
    *   `config/rbac/role.yaml` (generated by `task manifests`)
    *   `config/rbac/role_binding.yaml`
    *   `config/rbac/leader_election_role.yaml`
    *   `config/rbac/leader_election_role_binding.yaml`
    *   Kubebuilder-generated per-CRD persona RBAC ClusterRoles: `config/rbac/skill_{admin,editor,viewer}_role.yaml`, `config/rbac/skillcatalog_{admin,editor,viewer}_role.yaml`, `config/rbac/skillbinding_{admin,editor,viewer}_role.yaml`
    *   `config/manager/kustomization.yaml`
    *   `config/manager/manager.yaml` (`image: ghcr.io/kraftr-tech/carton-operator:dev`, `command: ["/carton-operator"]`, args `--server-image=ghcr.io/kraftr-tech/carton-server:dev`, `--leader-elect=true`, `--metrics-bind-address=:8080`, `--health-probe-bind-address=:8081`, HTTP probes on `:8081`)
    *   `config/samples/kustomization.yaml` (lists `namespace.yaml` before the three CRs)
    *   `config/samples/namespace.yaml` (`Namespace/platform-skills`)
    *   `config/samples/skill.yaml` (sample `Skill/sql-review` with `namespace: platform-skills`)
    *   `config/samples/skillcatalog.yaml` (sample `SkillCatalog/data-engineering` with `namespace: platform-skills`)
    *   `config/samples/skillbinding.yaml` (sample `SkillBinding/sql-review-exposure` with `namespace: platform-skills`)

#### 28. `README.md` (`Create`)

*   **Type / Scope**: User & Operator Documentation
*   **Proposed Changes**: Document pre-install cluster/CRI verification (Kubernetes >= 1.33 with `ImageVolume` enabled + `containerd >= 2.1` / `CRI-O >= 1.31`, or Kubernetes >= 1.36 GA), build/install commands, persona RBAC mapping using the generated `config/rbac/*_{admin,editor,viewer}_role.yaml` ClusterRoles (Publishers -> `skill-editor-role`, Platform Engineers -> `skillcatalog-editor-role`, Governors -> `skillbinding-editor-role`, Auditors -> `*-viewer-role`), `kubectl` governance and exposure-audit commands (`kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=...`), connecting Claude Code locally via `kubectl port-forward -n platform-skills svc/<catalog> 8080:8080` and `claude mcp add --transport http <catalog> http://127.0.0.1:8080/mcp` (scoped to dev/smoke testing vs. `Ingress`/`HTTPRoute` + `NetworkPolicy` for `:8080`/`:9090` in production, plus optional Kubernetes `ValidatingAdmissionPolicy` CEL for registry allowlists), local-skill collision migration and rolling-update client refetch guidance, and an SRE triage runbook mapping symptoms (missing skill, quarantined skill in startup logs / `carton_skills_quarantined`, `ImagePullBackOff` / `RolloutStalled`, `VersionConflict`, `VersionNotFound`, `UnresolvedBindings`, `MaxSkillsExceeded`) to `kubectl` commands, logs, and Prometheus metrics.

### Verification Plan

*   **Compilation / Build**:
    *   `task generate manifests` followed by `git diff --exit-code` confirms generated DeepCopy, RBAC, and CRD YAML (including CEL rules, OpenAPI patterns, and `selectableFields`) are up to date
    *   `task build-operator build-server`
*   **Unit Tests**:
    *   `task test` (`go test -race -coverprofile=cover.out ./internal/skills/... ./internal/mcpserver/... ./internal/httpserver/... ./internal/controller/...`) — excludes `//go:build integration` `envtest` suite
*   **Static Analysis & Linting**:
    *   `go vet ./...` and `task lint` (`golangci-lint run`) with zero warnings/errors
*   **Test Coverage Requirement**:
    *   Verify via `go tool cover -func=cover.out`: `>= 85%` statement coverage on `internal/skills` and `internal/controller/resolver.go`; `>= 80%` statement coverage on `internal/mcpserver` and `internal/httpserver`
*   **Integration Tests (`envtest`)**:
    *   `task test-integration` (`ENVTEST_K8S_VERSION=1.36.x`, `KUBEBUILDER_ASSETS="$(setup-envtest use 1.36.x -p path)" go test -tags=integration -race ./internal/controller/...`) validating CRD OpenAPI/CEL/`selectableFields` behavior and controller reconciliation of `Skill`, `SkillCatalog`, and `SkillBinding` against `kube-apiserver` + `etcd`
*   **End-to-End MVP Verification (Kubernetes >= 1.33/1.36 + Claude Code)**:
    *   Deploy operator + CRDs to a Kubernetes 1.33+/1.36+ cluster (e.g., `kind` with `ImageVolume` enabled and `containerd >= 2.1`, or v1.36 GA).
    *   Build and push a sample `FROM scratch` OCI skill image (`SKILL.md` at `/`, world-readable, plus a supporting file), capture its `@sha256:...` digest, substitute the digest into `config/samples/skill.yaml`, and run `kubectl apply -k config/samples/` (creating `Namespace/platform-skills` and the sample CRs).
    *   Verify `kubectl get skillcatalogs -n platform-skills`, `kubectl get skillbindings -n platform-skills --field-selector spec.skillRef.name=<skill>,spec.skillRef.version=1.0.0`, startup logs, and `curl` against pod admin `:9090/metrics` and `:9090/readyz`.
    *   Run `kubectl port-forward -n platform-skills svc/<catalog> 8080:8080`, register the endpoint in Claude Code (`claude mcp add --transport http <catalog> http://127.0.0.1:8080/mcp`), and confirm Claude Code lists, reads (`resources/read`), and invokes the bound skill.

--------------------------------------------------------------------------------

*Drafted with EGM*
