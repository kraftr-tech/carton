# internal

## Overview
The `internal` directory groups the private Go packages implementing both the Kubernetes operator reconciliation loop (`controller`) and the `carton-server` runtime stack (`skills`, `mcpserver`, `httpserver`), plus the `validation` report format shared by both. Together these packages load and validate mounted skill bundles from disk, expose them over SEP-2640 MCP-over-HTTP endpoints with health/metrics endpoints, and reconcile `Skill`, `SkillBinding`, and `SkillCatalog` CRDs into managed `Deployment` and `Service` workloads.

## Subdirectories & Boundaries
- controller: [./controller/README.md](./controller/README.md) - Kubernetes `SkillBindingReconciler` and `SkillCatalogReconciler` plus deterministic binding resolution (`ResolveForCatalog`) projecting accepted skills onto owned `apps/v1` `Deployment` and `core/v1` `Service` resources.
- httpserver: [./httpserver/README.md](./httpserver/README.md) - HTTP transport layer providing `AdminServer` (`/healthz`, `/readyz`, `/metrics`) and a hardened stateless Streamable HTTP MCP server (`/mcp`) with access logging, `Origin` rejection, and in-flight concurrency limiting.
- mcpserver: [./mcpserver/README.md](./mcpserver/README.md) - SEP-2640 (`io.modelcontextprotocol/skills`) MCP protocol layer registering `skills/list`, `skills/get`, and `skill://{name}/{+path}` resource handlers with bounded-cardinality Prometheus telemetry and large-read concurrency semaphores.
- skills: [./skills/README.md](./skills/README.md) - Filesystem skill loader (`LoadDir`), security/resource-limit validator, quarantine tracker, and `*os.Root`-confined in-memory `Catalog` for mounted skill directories.
- validation: [./validation/README.md](./validation/README.md) - Compact JSON skill validation report (`Report`, `Encode`, `Decode`) bounded to the kubelet termination message limit, written by `carton-server validate` in skill validation Jobs and read back by `controller` from the Job pod status.
