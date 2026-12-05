# Kubernetes MCP Skills Server & Operator (SEP-2640)

* **Author:** Cédric Moulard (`work@cedricmoulard.fr`)
* **Date:** 2026-12-04

## Overview

This project solves enterprise governance for AI coding agent skills. Today, there is no central policy for managing skills, and each user installs or edits skills ad hoc on their machine. The system distributes and shares domain-scoped skills from Kubernetes using the Model Context Protocol (MCP) Skills Extension (**SEP-2640**, capability `io.modelcontextprotocol/skills`, status Final).

Inspired by ToolHive's workload model and Kubernetes RBAC (`Role` / `RoleBinding`) while retaining declarative Kubernetes governance via Custom Resource Definitions (CRDs), MVP v1 consists of two components:

* **Kubernetes Operator (`Skill`, `SkillCatalog`, and `SkillBinding` CRDs)**:
  * **`Skill`**: A lightweight CR referencing a single immutable OCI image (`1 Skill = 1 OCI image`) containing `SKILL.md` and supporting text or binary files (up to SEP-2640's ceiling of 512 files and 16 MiB). No skill file bytes are stored in etcd.
  * **`SkillCatalog`**: A CR declaring a domain-scoped MCP skills catalog (`1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service` in v1) with a configurable skill ceiling (`maxSkillsPerCatalog`).
  * **`SkillBinding`**: A CR modeled on Kubernetes `RoleBinding` (`1 immutable skillRef` -> `N catalogRefs[]`, restricted to the same namespace in v1). Multiple `SkillBinding` objects can reference the same `Skill` or target the same `SkillCatalog` (allowing both centralized 1:N lists and separate per-team bindings). The operator computes the idempotent union of bound skills for each `SkillCatalog` and injects each bound `Skill` OCI image into the `SkillCatalog` `Deployment` using Kubernetes native OCI Image Volumes (`volumes[].image`, KEP-4639) mounted at distinct paths under a shared root (for example, `/skills/<skill-id>`).
* **Common Compiled MCP Server Image**: A single compiled, non-Python binary image (such as Go or Rust, shared by every `SkillCatalog` `Deployment`) implementing stateless MCP Streamable HTTP and full SEP-2640 compliance (`skills/list`, `skills/get`, and `resources/read` over `skill://` URIs with per-file SHA-256 digests and zero silent shadowing) directly from the mounted skill directories.

MVP v1 keeps one active version per skill and leaves skill authoring, endpoint authentication, and Kubernetes admission/content validation out of scope for v1. MVP v1 succeeds when a deployed `SkillCatalog` exposes a bound `Skill` that is discovered and usable directly in Claude Code.

## Analysis

All seven Goldfish review lenses (`egm-zoom-out`, `egm-design`, `egm-comprehension`, `egm-implementation-readiness`, `egm-codebase-details`, `egm-structural`, `egm-inventive-catalyst`) evaluated the initial proposal. Following iteration with the author, the architecture pivoted away from etcd payload storage, synchronous admission validation, and label-selector matching toward OCI Image Volumes, a common compiled MCP server binary, and explicit `RoleBinding`-style `SkillBinding` governance. Below is the consolidated analysis of resolved contradictions and residual risks that remain active for `/egm-draft`.

### 1. Payload Storage & etcd Limits (Resolved via Extraction)

* **Original Contradiction**: Supporting SEP-2640's 16 MiB / 512-file binary payload limit inside etcd (~1.5 MiB single-object cap, ~2 GiB default cluster quota) risked etcd exhaustion, API server watch-cache bloat, base64 ~33% overhead, non-atomic multi-object updates (torn reads and SHA-256 mismatches), and breaking v2 CRD migrations.
* **Applied Pattern (*Extraction / Taking Out*)**: Separate bulk content from Kubernetes control-plane metadata. Each `Skill` CR stays strictly lightweight (<= 64 KiB) and references one immutable OCI image (`1 Skill = 1 OCI image`), mounted read-only via Kubernetes native OCI Image Volumes (`volumes[].image`).
* **Secondary Trade-offs**:
  * Requires Kubernetes >= 1.33 (Beta feature gate enabled) or >= 1.36 (GA) and a compatible container runtime (`containerd`/`CRI-O`).
  * Introduces an external OCI registry dependency (network reachability, `imagePullSecrets`, and unreferenced image garbage collection).
  * Requires immutable digest pinning (`@sha256:...`) so kubelet and the operator deterministically detect skill updates; mutable tags such as `:latest` will silently drift or fail to trigger rollouts.
* **Ideal Final Result**: Kubernetes stores only kilobytes of declarative metadata per `Skill`, containerd shares pulled OCI layers across pods on the same node, and every `SkillCatalog` pod reads an atomic, read-only filesystem tree with zero etcd pressure.

### 2. Admission & Validation Deferred to Post-v1 (Runtime Invariants Still Enforced)

* **Original Contradiction**: Inspecting 16 MiB / 512-file OCI artifacts synchronously inside a Kubernetes Validating Admission Webhook risked API server timeouts (10–30s), webhook OOM kills under GitOps bursts, and cluster write-path outages when registries are slow or unreachable.
* **v1 Resolution**: Kubernetes admission validation (webhooks and custom pre-exposure validation pipelines) is deferred out of scope for MVP v1 and will be refined in later releases.
* **Runtime Enforcement Principle for `/egm-draft`**: Even when Kubernetes admission validation is added in later releases, the MCP server binary itself must always verify mounted skill directories at startup (valid `SKILL.md` YAML frontmatter, SEP-2640 512-file / 16 MiB limits, SHA-256 digests, and zero silent shadowing on frontmatter `name` collisions), surfacing offending skills clearly in structured logs and readiness/status signals. Deferring admission validation in v1 means operators only discover invalid OCI images or colliding skills at pod startup rather than at `kubectl apply` time.

### 3. 1:1 `SkillCatalog` Deployment Topology, Rolling Updates, and Runtime Economics

* **Contradiction (Pod-Per-Domain Isolation vs. Compute & Rollout Efficiency)**: Keeping `1 SkillCatalog = 1 Deployment` aligns with ToolHive's workload pattern and keeps operator reconciliation simple, while introducing linear pod/IP scaling per domain and rolling restarts whenever a bound `Skill` changes digest or a `SkillBinding` changes.
* **Applied Patterns (*Cheap Dispensables* + *Preliminary Action*)**:
  * Use one compiled, low-footprint binary image (non-Python, e.g., Go or Rust) across all `SkillCatalog` Deployments to keep baseline pod RAM small and startup fast.
  * Keep the HTTP data plane strictly stateless across replicas (no in-memory sticky `Mcp-Session-Id` dependency) so rolling updates and multi-replica Kubernetes `Service` routing do not break Claude Code requests.
  * Scan mounted `/skills/*` directories and pre-compute file inventories and SHA-256 digests once at startup (no per-request disk rescanning).
* **Secondary Trade-offs**:
  * Every `Skill` digest update or `SkillBinding` change mutates `Deployment` `PodSpec` `volumes[].image` / `volumeMounts`, triggering rolling restarts across all bound `SkillCatalog` Deployments and briefly interrupting active streams.
  * Mounting one OCI volume per bound `Skill` requires distinct `mountPath`s (to prevent mounts from masking one another) and increases `PodSpec` verbosity and pod startup time as skill count grows.
  * Base64-encoding a 16 MiB binary file in a JSON-RPC `resources/read` response allocates ~60+ MiB transient memory per in-flight request; the server must bound concurrent large reads (e.g., 4–8 per pod) and enforce HTTP timeouts and per-pod QPS rate limits.
* **Ideal Final Result**: Every `SkillCatalog` pod is a tiny, stateless, immutable HTTP server with pre-indexed read-only skills mounted by kubelet, decoupled from Kubernetes APIs and CRD schemas at runtime.

### 4. RBAC Governance (`SkillBinding`), Skill Identity, Token Economics, and Observability

* **Explicit Governance & RBAC Separation via `SkillBinding`**: Replacing label selectors with a `RoleBinding`-style `SkillBinding` (`1 immutable skillRef` -> `N catalogRefs[]`, evaluated as an idempotent union) closes the label-injection gap (editing a `Skill`'s labels can no longer inject untrusted skills into matching catalogs) and lets organizations separate Kubernetes RBAC across skill authors (`Skill`), catalog operators (`SkillCatalog`), and domain governance (`SkillBinding`). Because `spec.skillRef.name` is scalar, CRD `selectableFields` (GA in Kubernetes 1.32+) enables native `kubectl get skillbindings --field-selector spec.skillRef.name=<skill>` queries to answer where a skill is exposed.
  * *Trade-offs to handle in `/egm-draft`*: Reconciler watches and fans out across three CRDs (`Skill`, `SkillBinding`, `SkillCatalog`), handles dangling references (deleted `Skill` or `SkillCatalog`), deduplicates duplicate `(Skill, SkillCatalog)` pairs idempotently, and reports per-`catalogRef` status inside `SkillBinding.status`. Because `catalogRefs[]` is an array, `selectableFields` cannot filter by target catalog; answering which skills a catalog exposes relies on `SkillCatalog.status`.
* **Skill Identity & Anti-Shadowing (*Segmentation* + *Blessing in Disguise*)**: Kubernetes `metadata.name` uniqueness does not guarantee unique `SKILL.md` frontmatter `name` values across two distinct `Skill` CRs bound to the same `SkillCatalog`. Decouple Kubernetes `metadata.name` from logical SEP-2640 skill identity in the `Skill` schema (preserving an additive path for future multi-version coexistence), bind each mounted volume to a distinct `mountPath`, and enforce deterministic fail-closed collision detection (no silent shadowing) with explicit status/log reporting naming both colliding skills.
* **LLM Token Budget Guardrails**: Explicit bindings eliminate accidental match-all selector explosions (`{}`), while a configurable `maxSkillsPerCatalog` ceiling (default 25–50) on `SkillCatalog` bounds both mounted OCI volumes and `skills/list` LLM context overhead, surfacing a degraded status condition on overflow, paired with `skills/list` cursor pagination.
* **Namespace Topology & Schema Forward-Compatibility**: MVP v1 restricts `SkillBinding` to the same namespace as its `Skill` and `SkillCatalog`. Starting CRDs at `v1alpha1` preserves a direct additive evolution path toward enterprise cross-namespace sharing (analogous to `ClusterRole` + `RoleBinding`, such as a `ClusterSkill` referenced by a namespaced `SkillBinding`) and per-binding version pinning. Keep `SkillCatalog.spec` focused on MCP skill-catalog semantics with a bounded override stanza (`podTemplateSpec` / resource overrides) rather than duplicating Deployment fields.
* **Unauthenticated v1 Exposure & Auth Migration**: Treat v1 endpoints as **unauthenticated cluster-internal HTTP (`ClusterIP` default)** rather than internet-exposed `LoadBalancer`/`Ingress`. Document the exact Claude Code connection contract (`Service` port, Streamable HTTP path, `SkillCatalog.status` endpoint info, `port-forward` vs. `Ingress`/`HTTPRoute`), keep HTTP middleware decoupled from SEP-2640 handlers via an extensible request principal interface, and enforce fail-closed rollback rules when authentication is added in v2. Also document developer migration from ad-hoc local Claude Code skills to avoid local-vs-MCP name collisions.
* **Observability & SRE Triage**: Because MCP Streamable HTTP returns HTTP `200 OK` even on JSON-RPC errors, mandate:
  * OpenTelemetry distributed tracing (W3C `traceparent`) and bounded-cardinality protocol metrics (`mcp_requests_total`, `mcp_request_duration_seconds`, `mcp_response_bytes`, `skill_integrity_mismatch_total`, operator workqueue/fan-out metrics), omitting raw file contents from logs.
  * Separate internal-only admin port for `/metrics`, `/healthz`, and `/readyz` (Readiness gated on initial skill directory indexing and collision-free startup; Liveness isolated to process responsiveness).
  * Kubernetes `status` subresources (`observedGeneration`, standard `Conditions`, resolved skill inventory on `SkillCatalog`, per-`catalogRef` binding status on `SkillBinding`, `kubectl` printer columns) and `Events` across CRDs, with strictly unidirectional state observation (`SkillCatalog` and `SkillBinding` observe `Skill`; `Skill.status` never tracks consumers) and safe deletion semantics without per-consumer finalizer deadlocks.

## Goals vs. Non-Goals

* **In-Scope Goals:**
  * Distribute enterprise domain-scoped skills over stateless MCP Streamable HTTP with full compliance to SEP-2640 (`io.modelcontextprotocol/skills`: `skills/list`, `skills/get`, `resources/read` over `skill://` URIs, SHA-256 digests, up to 512 files and 16 MiB, zero silent shadowing).
  * Build a Kubernetes operator managing three lightweight `v1alpha1` CRDs (`Skill`, `SkillCatalog`, `SkillBinding`), where `1 Skill = 1 OCI image`, `1 SkillCatalog = 1 Deployment` running a common compiled (non-Python) MCP server image, and `SkillBinding` (`1 immutable skillRef` -> `N catalogRefs[]`, idempotent union within the same namespace) governs exposure via Kubernetes RBAC and native OCI Image Volumes (`volumes[].image`).
  * Enable native `kubectl --field-selector spec.skillRef.name=<skill>` queries on `SkillBinding` via CRD `selectableFields` (K8s 1.32+ GA), and bound each `SkillCatalog` with a configurable `maxSkillsPerCatalog` limit.
  * Enforce a single active version per `Skill` in MVP v1 while keeping CRD schemas forward-compatible for multi-version coexistence, authentication, and cross-namespace sharing (e.g., `ClusterSkill`).
  * Provide Kubernetes and runtime observability (`status` conditions, resolved skill catalog, per-target binding status, `kubectl` printer columns, events, protocol-aware metrics, and isolated admin health/metrics endpoints).
  * Validate MVP v1 end to end by deploying a `SkillCatalog`, binding a `Skill` via `SkillBinding`, and discovering and invoking that skill in Claude Code.
* **Out-of-Scope Non-Goals:**
  * Skill validation in Kubernetes (validating admission controller webhooks and pre-exposure validation pipelines are deferred to post-v1; the runtime server still enforces SEP-2640 non-shadowing and startup verification).
  * Skill authoring workflows, OCI build pipelines, and upstream source management (focus strictly on distribution).
  * Authentication and authorization on MCP HTTP endpoints in MVP v1 (endpoints are unauthenticated cluster-internal `ClusterIP` in v1).
  * Multi-version skill coexistence and per-binding version pinning in MVP v1.
  * Cross-namespace skill binding (`ClusterSkill`) in MVP v1.
  * Executing tools or arbitrary code from skills on the server (skills are read-only resources).

## Alternatives Weighed

* **Label Selectors on `SkillCatalog` or Inline `skillRefs` Inside `SkillCatalog`**: Rejected by author in favor of `SkillBinding`. Label selectors allow any actor with write access to `Skill` labels to inject skills into matching catalogs and obscure static auditability ("where is this skill exposed?"). Inline `skillRefs` inside `SkillCatalog` prevent separating Kubernetes RBAC between catalog infrastructure management and skill-to-catalog binding governance.
* **Strict 1:1 `SkillBinding` (`1 skillRef` -> `1 catalogRef`)**: Evaluated alongside 1:N. Author selected Kubernetes `RoleBinding`-style 1:N (`1 skillRef` -> `N catalogRefs[]`, additive idempotent union) because it subsumes 1:1 (separate teams can still create single-target `SkillBinding` objects for isolated RBAC/GitOps) while avoiding mandatory `N_skills x N_catalogs` object sprawl under centralized management.
* **CRD Naming (`McpServer` and `MCPSkillCatalog`)**: `McpServer` was rejected by author because the CRD only exposes SEP-2640 skills (never arbitrary MCP tools) and collides with existing Kubernetes MCP operators (`MCPServer` in ToolHive, `kmcp`, OpenDataHub). `MCPSkillCatalog` was narrowed to `SkillCatalog` for symmetry with `Skill` and standard Kubernetes API conventions (where the MCP protocol context lives in the CRD API group rather than prefixed on one Kind).
* **Inline Skill Payloads in `Skill` CRs or Sharded Payloads in `ConfigMap` / `SkillResource` CRs**: Rejected by author after Goldfish review. etcd's ~1.5 MiB object cap and 2 GiB default quota conflict with SEP-2640's 16 MiB / 512-file ceiling, causing base64 bloat, API watch-cache pressure, non-atomic multi-object updates (torn reads / SHA-256 mismatches), and breaking v2 migrations. Replaced with `1 Skill = 1 OCI image`.
* **Python / FastMCP Server Runtime**: Rejected by author for runtime performance and memory footprint reasons (baseline RAM per pod and Python asyncio overhead on 16 MiB base64 JSON-RPC payloads). Replaced with a compiled binary runtime (Go or Rust).
* **ToolHive `MCPServer` Directly Without Custom CRDs or Operator**: Rejected by author as the primary model because it removes declarative `Skill` / `SkillBinding` RBAC governance (requiring manual volume lists in every `MCPServer` manifest). Its workload pattern (common server image + OCI image volumes on a dedicated `Deployment` + bounded `podTemplateSpec` overrides) is adopted as inspiration for our own operator.
* **Zero-Operator Alternatives (Claude Code Private Git Plugin Marketplaces or Single Stateless Multi-Domain HTTP Server)**: Considered via YAGNI review; rejected by author in favor of native Kubernetes CRD integration, RBAC separation, and GitOps alignment.
* **Shared Multi-Tenant MCP Gateway Deployment**: Considered to reduce pod count across domains; not chosen for MVP v1 because author selected `1 SkillCatalog = 1 Deployment` for workload isolation and operational simplicity (while `SkillCatalog` and `SkillBinding` stay decoupled enough to support a shared gateway topology later without renaming the API).
* **Sidecar Sync (`git-sync` / OCI Syncer) or `PVC ReadWriteMany` Storage**: Considered as alternatives to native OCI Image Volumes; deferred in favor of Kubernetes native `volumes[].image` (KEP-4639) to avoid sync sidecar code, duplicate per-pod pulls, or RWX StorageClass dependencies (accepting the Kubernetes 1.33+/1.36+ cluster requirement and rolling restarts on skill updates).
* **Validating Admission Controller in MVP v1**: Deferred by author to post-v1 to keep MVP minimal and avoid synchronous admission timeouts/registry coupling on 16 MiB OCI images.
* **Multi-Version Coexistence & Endpoint Authentication in MVP v1**: Deferred by author to keep MVP minimal while reserving forward-compatible CRD schema hooks for v2.

## Key Decisions & Staging for Next Steps

Resolved decisions carried forward into `/egm-draft`:

1. **Architecture & Workload Model**: Custom Kubernetes operator with three `v1alpha1` CRDs (`Skill`, `SkillCatalog`, `SkillBinding`); `1 Skill = 1 OCI image` (digest-pinned); `1 SkillCatalog = 1 Deployment` + `ClusterIP` `Service` running a single common compiled MCP server image.
2. **Governance & Skill Delivery Mechanism**: `SkillBinding` (`1 immutable skillRef` -> `N catalogRefs[]`, same-namespace in v1, idempotent union across bindings, CRD `selectableFields` on `spec.skillRef.name`) separates RBAC across skill definitions, catalog workloads, and exposure decisions. The operator mounts bound `Skill` OCI images into each `SkillCatalog` `Deployment` via Kubernetes native OCI Image Volumes (`volumes[].image`, KEP-4639, requiring K8s 1.33+ Beta / 1.36+ GA) at distinct read-only `mountPath`s, triggering rolling restarts on changes.
3. **Runtime & Tech Stack**: Compiled, non-Python server binary implementing stateless MCP Streamable HTTP and full SEP-2640 compliance, verifying mounted directories once at startup (frontmatter `SKILL.md`, 512-file / 16 MiB limits, SHA-256 digests, and zero silent shadowing). Standardizing on **Go** (`controller-runtime`/kubebuilder for the operator + Go binary for the MCP server) avoids polyglot drift; exact Go vs. Rust choice and MCP SDK selection will be finalized in `/egm-draft`.
4. **MVP v1 Scope Boundaries & Guardrails**: Kubernetes admission validation, endpoint authentication, skill authoring, cross-namespace bindings (`ClusterSkill`), and multi-version coexistence are out of scope for v1. Carry forward `maxSkillsPerCatalog` cap (default 25–50), per-pod concurrency/QPS limits for 16 MiB reads, isolated admin port (`/metrics`, `/healthz`, `/readyz`), protocol-aware OTel/Prometheus telemetry, unidirectional status reporting (including per-`catalogRef` status on `SkillBinding`), fail-closed startup collision detection, and a documented Claude Code connection path.
5. **Open Items to Finalize in `/egm-draft`**:
   * Final language/SDK selection (Go operator + Go MCP server vs. Go operator + Rust MCP server) and SEP-2640 conformance test plan.
   * Exact CRD schemas (`Skill`, `SkillCatalog`, `SkillBinding` specs/statuses, API group name, `skillRef` immutability, `selectableFields` declaration, `imagePullSecrets` plumbing, dangling-reference handling, and operator-to-server configuration contract).
   * Exact failure policy when a mounted `Skill` OCI image is unreadable, malformed, or collides on `SKILL.md` frontmatter `name` at pod startup (fail pod Readiness vs. quarantine invalid/colliding skills while keeping healthy skills available).
   * Documented Claude Code connection workflow for MVP v1 (`ClusterIP` + `port-forward` vs. optional `Ingress`/`HTTPRoute`).
