# carton-operator (`cmd/operator`)

## Overview
`carton-operator` is the Kubernetes operator entrypoint binary (`package main`) that configures and runs a `sigs.k8s.io/controller-runtime` manager for `SkillCatalog` and `SkillBinding` resources in `mcp.kraftr.tech/v1alpha1`. It wires CLI flag validation, JSON structured logging to `stdout`, Kubernetes `client-go` and `mcpv1alpha1` runtime schemes, label-filtered `Deployment`, `Service`, `Pod`, and `Secret` caches, optional leader election, metrics/health probe servers, and the `SkillCatalogReconciler` and `SkillBindingReconciler` controllers.

## Interface
- **CLI Flags** (`FlagSet` `"carton-operator"`, parsed by `parseFlags` in `main.go`):
  - `--metrics-bind-address` (`string`, default `":8080"`): Address the metrics endpoint binds to (`"0"` disables) (`[main.go:--metrics-bind-address]`).
  - `--health-probe-bind-address` (`string`, default `":8081"`): Address the health probe endpoint binds to (`"0"` disables) (`[main.go:--health-probe-bind-address]`).
  - `--leader-elect` (`bool`, default `false`): Enables leader election for the controller manager (`[main.go:--leader-elect]`).
  - `--server-image` (`string`, default `""`, required): Container image used for managed `carton-server` `Deployment`s (`[main.go:--server-image]`).
  - `--server-log-level` (`string`, default `"info"`): Log level passed to `carton-server` pods (`debug`, `info`, `warn`, or `error`) (`[main.go:--server-log-level]`).
- **Build & Process Symbols**:
  - `version` (`var version = "dev"`): Build-time version string injected via `-ldflags "-X main.version=..."` (`[main.go:version]`).
  - Exit codes: `exitOK = 0`, `exitError = 1`, `exitUsage = 2` (`[main.go:exitOK]`, `[main.go:exitError]`, `[main.go:exitUsage]`).
  - Manager constants: `leaderElectionID = "carton.mcp.kraftr.tech"`, `eventRecorderID = "carton-operator"` (`[main.go:leaderElectionID]`, `[main.go:eventRecorderID]`).
  - `validLogLevels`: Allowed log level set (`"debug"`, `"info"`, `"warn"`, `"error"`) (`[main.go:validLogLevels]`).
  - `config` struct (`metricsBindAddress`, `healthProbeBindAddress`, `leaderElect`, `serverImage`, `serverLogLevel`) (`[main.go:config]`).
  - `parseFlags(args []string, stderr io.Writer) (config, error)`: Parses and validates CLI flags (`[main.go:parseFlags]`).
  - `newScheme() (*runtime.Scheme, error)`: Registers `clientgoscheme.AddToScheme` and `mcpv1alpha1.AddToScheme` (`[main.go:newScheme]`).
  - `newManager(restCfg *rest.Config, cfg config, scheme *runtime.Scheme) (ctrl.Manager, error)`: Constructs the manager with label-filtered caches, `SkillCatalogReconciler`, `SkillBindingReconciler`, and `healthz`/`readyz` probes (`[main.go:newManager]`).
  - `run(ctx context.Context, args []string, stdout, stderr io.Writer, getConfig func() (*rest.Config, error)) int`: Orchestrates flag parsing, logger setup, manager initialization, and lifecycle execution (`[main.go:run]`).
  - `main()`: Process entrypoint wiring OS signal handling, Kubernetes REST config loading, and `os.Exit` (`[main.go:main]`).

## Invariants
- `parseFlags` uses `flag.ContinueOnError` and rejects any trailing positional arguments (`fs.NArg() > 0`) (`[main.go:parseFlags]`).
- `--server-image` is trimmed with `strings.TrimSpace` and must be non-empty; otherwise `parseFlags` returns an error (`[main.go:parseFlags]`).
- `--server-log-level` is trimmed and lowercased and must exist in `validLogLevels` (`"debug"`, `"info"`, `"warn"`, `"error"`) (`[main.go:parseFlags]`, `[main.go:validLogLevels]`).
- `run` returns `exitUsage` (`2`) on any `parseFlags` error and suppresses the `"carton-operator: ..."` `stderr` line only when `errors.Is(err, flag.ErrHelp)` (`[main.go:run]`, `[main.go:exitUsage]`).
- `run` returns `exitError` (`1`) if `newScheme`, `getConfig`, `newManager`, or `mgr.Start(ctx)` fails, and returns `exitOK` (`0`) only when `mgr.Start(ctx)` returns `nil` (`[main.go:run]`, `[main.go:exitError]`, `[main.go:exitOK]`).
- `newScheme` requires both `clientgoscheme.AddToScheme` and `mcpv1alpha1.AddToScheme` to succeed (`[main.go:newScheme]`).
- `newManager` restricts the controller-runtime cache for `*appsv1.Deployment`, `*corev1.Service`, `*batchv1.Job` and `*corev1.Pod` (skill validation Jobs and their pods, read for validation reports) to objects matching `controller.ManagedByLabel == controller.ManagedByValue`, and the `*corev1.Secret` cache to objects matching `controller.SkillPullSecretLabel == controller.SkillPullSecretLabelValue` (`[main.go:newManager]`).
- `newManager` fixes `LeaderElectionID` to `"carton.mcp.kraftr.tech"` and the event recorder ID to `"carton-operator"`, and fails if `SkillCatalogReconciler`, `SkillReconciler` (with `ServerImage` set from `--server-image`), `SkillBindingReconciler`, `healthz`, or `readyz` setup returns an error (`[main.go:leaderElectionID]`, `[main.go:eventRecorderID]`, `[main.go:newManager]`).

## Side Effects
- `parseFlags` directs `FlagSet` usage and parse error output to `stderr`, and `run` writes non-help flag errors to `stderr` (`[main.go:parseFlags]`, `[main.go:run]`).
- `run` initializes a JSON `slog.Logger` at `slog.LevelInfo` writing to `stdout`, sets the global controller-runtime logger via `ctrl.SetLogger`, and logs startup metadata and runtime errors to `stdout` (`[main.go:run]`).
- `newManager` binds metrics and health probe HTTP servers (unless disabled with `"0"`) with `healthz.Ping` and `readyz` (`healthz.Ping`) endpoints, configures leader election when `--leader-elect` is `true`, and creates a Kubernetes event recorder (`[main.go:newManager]`).
- `mgr.Start(ctx)` starts Kubernetes API informer caches/watches and runs `SkillCatalogReconciler`, `SkillReconciler` and `SkillBindingReconciler` reconciliation loops (`[main.go:run]`).
- `main` installs OS signal handlers via `ctrl.SetupSignalHandler()`, loads Kubernetes REST config via `ctrl.GetConfig`, and terminates the process via `os.Exit` (`[main.go:main]`).

## Verification
- Run: `go test ./cmd/operator/...`
