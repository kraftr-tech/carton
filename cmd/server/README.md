# carton-server (`cmd/server`)

## Overview
`carton-server` is the CLI entrypoint and lifecycle coordinator (`package main`) for serving SEP-2640 skills mounted under `--skills-dir` over stateless MCP Streamable HTTP. It parses and validates CLI flags, starts the admin HTTP listener (`/healthz`, `/readyz`, `/metrics`) before indexing skills via `internal/skills`, wires `internal/mcpserver` metrics and handlers into `internal/httpserver` listeners, gates readiness on zero quarantined skills, and performs ordered graceful shutdown on OS signals or listener failure. The `validate` subcommand runs the same indexing once and writes a compact `internal/validation` report (loaded skills with their `frontmatter.name`, or quarantine reasons) to the termination message of the operator's skill validation `Job`s.

## Interface
- **CLI Flags** (`FlagSet` `"carton-server"`, parsed by `parseFlags` in `main.go`):
  - `--skills-dir` (`string`, default `"/skills"`): Directory containing one subdirectory per skill (`[main.go:--skills-dir]`).
  - `--mcp-addr` (`string`, default `":8080"`): MCP Streamable HTTP listen address (`[main.go:--mcp-addr]`).
  - `--admin-addr` (`string`, default `":9090"`): Admin listen address for `/healthz`, `/readyz`, and `/metrics` (`[main.go:--admin-addr]`).
  - `--max-in-flight` (`int`, default `httpserver.DefaultMaxInFlight`): Maximum concurrent MCP HTTP requests (`[main.go:--max-in-flight]`).
  - `--max-concurrent-large-reads` (`int`, default `2`): Maximum concurrent reads of files larger than 256 KiB (`[main.go:--max-concurrent-large-reads]`).
  - `--compat-tools` (`bool`, default `true`): Expose the `list_skills`, `get_skill`, and `read_skill_file` tools and server `instructions` for MCP clients without SEP-2640 support; `false` disables them (`[main.go:--compat-tools]`).
  - `--log-level` (`string`, default `"info"`): Structured log level (`debug`, `info`, `warn`, or `error`) (`[main.go:--log-level]`).
- **`validate` subcommand** (`carton-server validate [flags]`, handled by `runValidate` in `main.go`):
  - `--skills-dir` (`string`, default `"/skills"`): Directory to index (`[main.go:runValidate]`).
  - `--report-file` (`string`, default `"/dev/termination-log"`): File receiving the JSON `validation.Report` (`[main.go:runValidate]`).
- **Build & Process Symbols**:
  - `version` (`var version = "dev"`): Build-time version string injected via `-ldflags "-X main.version=..."` (`[main.go:version]`).
  - Exit codes: `exitOK = 0`, `exitError = 1`, `exitUsage = 2` (`[main.go:exitOK]`, `[main.go:exitError]`, `[main.go:exitUsage]`).
  - Drain timeouts: `mcpDrainTimeout = 15 * time.Second`, `adminDrainTimeout = 5 * time.Second` (`[main.go:mcpDrainTimeout]`, `[main.go:adminDrainTimeout]`).
  - `onListening` (`var onListening = func(_, _ net.Addr) {}`): Package-level hook invoked with `(ln.Addr(), adminLn.Addr())` once both listeners are serving (`[main.go:onListening]`).
  - `config` struct (`skillsDir`, `mcpAddr`, `adminAddr`, `maxInFlight`, `maxConcurrentLargeReads`, `logLevel`) (`[main.go:config]`).
  - `logLevels`: Map translating `"debug"`, `"info"`, `"warn"`, `"error"` to `slog.Level` values (`[main.go:logLevels]`).
  - `parseFlags(args []string, stderr io.Writer) (config, error)`: Parses and validates CLI flags (`[main.go:parseFlags]`).
  - `run(ctx context.Context, args []string, stdout, stderr io.Writer) int`: Orchestrates startup, indexing, serving, and graceful shutdown (`[main.go:run]`).
  - `runValidate(args []string, stdout, stderr io.Writer) int`: One-shot validator behind the `validate` subcommand (`[main.go:runValidate]`).
  - `logCatalog(logger *slog.Logger, catalog *skills.Catalog)`: Logs every loaded and quarantined skill and returns them with per-reason quarantine counts; shared by `run` and `runValidate` (`[main.go:logCatalog]`).
  - `serveErr(name string, err error) error`: Normalizes listener `Serve` return errors (`[main.go:serveErr]`).
  - `main()`: Entrypoint installing signal notification context (`os.Interrupt`, `syscall.SIGTERM`) and calling `os.Exit` (`[main.go:main]`).

## Invariants
- `parseFlags` uses `flag.ContinueOnError` and rejects extra positional arguments (`fs.NArg() > 0`), non-positive `--max-in-flight` (`<= 0`), non-positive `--max-concurrent-large-reads` (`<= 0`), and case-insensitive `--log-level` values outside `logLevels` (`[main.go:parseFlags]`, `[main.go:logLevels]`).
- `run` dispatches to `runValidate` when `args[0] == "validate"` (`[main.go:run]`).
- `runValidate` returns `exitOK` (`0`) when indexing succeeds, **including when skills are quarantined** (the quarantine is the validation result carried by the report); it returns `exitError` (`1`) when `skills.LoadDir` fails (after writing a report with `Error` set) or when the report cannot be encoded or written, and `exitUsage` (`2`) on flag errors or extra arguments (`[main.go:runValidate]`).
- `runValidate` writes the report with `validation.Encode`, so it never exceeds `validation.MaxEncodedBytes` (`4096`, the kubelet termination message limit) (`[main.go:runValidate]`).
- `run` returns `exitUsage` (`2`) on any `parseFlags` error and prints `"carton-server: <err>"` to `stderr` unless `errors.Is(err, flag.ErrHelp)` (`[main.go:run]`, `[main.go:exitUsage]`).
- The admin TCP listener binds and begins serving before `skills.LoadDir(cfg.skillsDir)` is called so `/healthz` and `/readyz` remain reachable while skills are indexed (`[main.go:run]`).
- Errors from `skills.LoadDir`, `mcpserver.New`, or `net.Listen("tcp", cfg.mcpAddr)` call `shutdownAdmin()` and return `exitError` (`1`) (`[main.go:run]`, `[main.go:exitError]`).
- `admin.SetReady(true)` is called only when `len(catalog.Quarantined()) == 0`; any quarantined skill withholds readiness (`[main.go:run]`).
- `run` blocks in `select` until `ctx.Done()` or either server reports an error on `errc` (buffered capacity `2`); a listener failure sets the return code to `exitError` (`1`) (`[main.go:run]`).
- Shutdown sequence is deterministic: `admin.SetReady(false)`, then `httpSrv.Shutdown` with `mcpDrainTimeout` (`15s`; errors set `exitError`), then `shutdownAdmin()` with `adminDrainTimeout` (`5s`), followed by deferred `catalog.Close()` (`[main.go:run]`, `[main.go:mcpDrainTimeout]`, `[main.go:adminDrainTimeout]`).
- `serveErr` returns `nil` when `err == nil` or `errors.Is(err, http.ErrServerClosed)`; otherwise it wraps the error as `"%s listener: %w"` (`[main.go:serveErr]`).

## Side Effects
- `main` registers OS signal notifications for `os.Interrupt` and `syscall.SIGTERM` via `signal.NotifyContext` and terminates the process via `os.Exit` (`[main.go:main]`).
- `parseFlags` directs `flag.FlagSet` help and parse output to `stderr`, and `run` writes non-help parse errors to `stderr` (`[main.go:parseFlags]`, `[main.go:run]`).
- `run` writes JSON-formatted `slog` records at `cfg.logLevel` to `stdout` (`[main.go:run]`).
- `runValidate` reads the skill directory tree via `skills.LoadDir`, closes the catalog, writes JSON `slog` records to `stdout`, and writes the report to `--report-file` with mode `0600` (`[main.go:runValidate]`).
- `run` reads the skill directory tree from disk via `skills.LoadDir(cfg.skillsDir)` and releases open catalog resources via `catalog.Close()` (`[main.go:run]`).
- `run` binds TCP sockets on `cfg.adminAddr` and `cfg.mcpAddr` and serves `httpserver.NewAdminServer` and `httpserver.NewMCPServer` in background goroutines (`[main.go:run]`).
- `run` instantiates `mcpserver.NewMetrics()`, records skill and quarantine counts via `metrics.SetSkillsCounts`, updates readiness via `admin.SetReady`, and invokes `onListening(ln.Addr(), adminLn.Addr())` (`[main.go:run]`, `[main.go:onListening]`).

## Verification
- Run: `go test ./cmd/server/...`
