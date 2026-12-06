# Contributing to Carton

Thank you for your interest in contributing to **Carton**! This guide covers setting up the development environment, coding conventions, testing requirements, and the pull request workflow.

Before making substantial architectural changes, please read the design document at [docs/designs/carton.md](docs/designs/carton.md) and open an issue to discuss your proposal.

## Repository Layout

```text
api/v1alpha1/           CRD Go types (Skill, SkillCatalog, SkillBinding) and DeepCopy codegen
cmd/operator/           carton-operator binary entrypoint
cmd/server/             carton-server binary entrypoint
config/                 Kustomize manifests (CRDs, RBAC, manager Deployment, samples)
docs/designs/           Architecture and design documentation
examples/skills/        Sample SEP-2640 skill bundle for local smoke testing
internal/controller/    Deterministic resolver, SkillCatalog & SkillBinding reconcilers, envtest suite
internal/httpserver/    MCP Streamable HTTP transport, guardrails, and :9090 admin listener
internal/mcpserver/     SEP-2640 MCP handlers and bounded-cardinality Prometheus metrics
internal/skills/        Startup skill directory scanner, validator, and quarantine engine
```

## Development Environment

### Prerequisites

- [`mise`](https://mise.jdx.dev/) (manages every pinned tool declared in `mise.toml` / `mise.lock`: Go `1.27.4`, `kubebuilder`, `kustomize`, `task`, `golangci-lint`, `kubectl`, `kind`, `controller-gen`, and `setup-envtest`)
- Docker (or Colima / OrbStack) for building multi-arch container images and running local `kind` end-to-end checks (see [docs/local-kind.md](docs/local-kind.md))

### Setup

```bash
git clone https://github.com/kraftr-tech/carton.git
cd carton
mise trust
mise install
```

Verify your toolchain:

```bash
task --list
```

## Development Workflow

### 1. Code Generation & Manifests

Whenever you modify CRD types under `api/v1alpha1/` or `+kubebuilder:rbac` markers under `internal/controller/`, regenerate DeepCopy code, CRDs, and RBAC manifests:

```bash
task generate manifests
```

Never hand-edit generated files (`api/v1alpha1/zz_generated.deepcopy.go`, `config/crd/bases/*.yaml`, or `config/rbac/role.yaml`). CI fails if `task generate manifests` produces any diff.

Validate all Kustomize overlays:

```bash
kustomize build config/crd > /dev/null
kustomize build config/default > /dev/null
kustomize build config/samples > /dev/null
```

### 2. Formatting, Static Analysis & Linting

```bash
task fmt vet lint
golangci-lint run --build-tags=integration
```

Rules are configured in `.golangci.yml` (`gofmt`, `goimports` with local prefix `github.com/kraftr-tech/carton`, `govet`, `errcheck`, `staticcheck`, `ineffassign`, `gosec`, and `revive`).

### 3. Unit Tests & Coverage Thresholds

```bash
task test
task cover
```

Pull requests must preserve the following minimum statement coverage thresholds enforced in CI:

| Scope | Minimum Statement Coverage |
| :--- | :--- |
| `internal/skills` | `>= 85%` |
| `internal/controller/resolver.go` | `>= 85%` |
| `internal/mcpserver` | `>= 80%` |
| `internal/httpserver` | `>= 80%` |

### 4. `envtest` Integration Tests

Integration tests run against a real `kube-apiserver` and `etcd` via `setup-envtest` (defaulting to `ENVTEST_K8S_VERSION=1.36.x`):

```bash
task test-integration
```

To test against an earlier Kubernetes version that requires the Beta `ImageVolume` feature gate (`1.33.x`–`1.35.x`), override `ENVTEST_K8S_VERSION` (`suite_test.go` automatically appends `--feature-gates=ImageVolume=true`):

```bash
task test-integration ENVTEST_K8S_VERSION=1.35.x
```

### 5. Local Smoke Testing & Container Builds

Run `carton-server` locally against `examples/skills`:

```bash
task run-server
```

Build binaries and container images:

```bash
task build-operator build-server
task docker-build-operator docker-build-server
```

## Architecture & Coding Guidelines

- **License Headers**: Include the Apache-2.0 header from [hack/boilerplate.go.txt](hack/boilerplate.go.txt) at the top of every new `.go` file.
- **Keep the MCP Server Kubernetes-Agnostic**: Packages under `internal/skills`, `internal/mcpserver`, `internal/httpserver`, and `cmd/server` must have zero Kubernetes API or `controller-runtime` imports.
- **No Skill Payloads in etcd**: Keep `Skill` CRDs limited to metadata and digest-pinned OCI references (`@sha256:...`).
- **CRD Validation Without Webhooks (v1)**: Express schema and immutability rules via OpenAPI v3 and CEL markers (`+kubebuilder:validation:XValidation`) within Kubernetes's AOT CEL cost budget.
- **Bounded-Cardinality Telemetry**: Never use unbounded values (raw URIs, skill names, client IPs) as Prometheus metric labels. Keep sensitive or bulk file contents out of structured logs.
- **Deterministic Reconciliation**: Keep `ResolveForCatalog` pure (reading only `spec`), preserve deterministic sorting, and avoid custom finalizers in v1.

## Commit & Pull Request Guidelines

- Follow [Conventional Commits](https://www.conventionalcommits.org/) for commit messages and PR titles (for example, `feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`).
- Keep PRs focused on a single concern and include unit and/or `envtest` tests covering new behavior or bug fixes.
- Ensure all CI checks pass before requesting review:
  1. `verify`: `task generate manifests` (clean diff), `kustomize build`, `task vet lint`, `golangci-lint run --build-tags=integration`, `task build-operator build-server`
  2. `test`: `task test` (`-race`) and statement coverage thresholds
  3. `test-integration`: `task test-integration` (`envtest`, `-race`)
  4. `docker`: multi-arch (`linux/amd64`, `linux/arm64`) builds for `Dockerfile.operator` and `Dockerfile.server`

## Reporting Issues & Security

- For bugs and feature requests, open a GitHub issue with reproduction steps, Kubernetes/CRI versions (where relevant), and operator/server logs.
- For security vulnerabilities, please avoid filing a public issue; contact the maintainer directly (`work@cedricmoulard.fr`) with details so the issue can be addressed before public disclosure.

## License

By contributing to Carton, you agree that your contributions will be licensed under the [Apache License, Version 2.0](LICENSE).
