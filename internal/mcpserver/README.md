# mcpserver (`internal/mcpserver`)

## Overview
Package `mcpserver` implements the SEP-2640 (`io.modelcontextprotocol/skills`) MCP protocol layer on top of a `skills.Catalog`. It registers `skills/list`, `skills/get`, the `skill://{name}/{+path}` resource-read template, one listed resource per skill entrypoint (`skill://<name>/SKILL.md`), and (unless disabled) the `list_skills`, `get_skill`, and `read_skill_file` compatibility tools for MCP clients without SEP-2640 support (see [compat-tools.md](../../docs/designs/compat-tools.md)) on an `*mcp.Server`, while enforcing bounded-cardinality Prometheus telemetry, structured request logging, pagination bounds, and semaphore-limited concurrency for large resource reads.

## Interface
- `[metrics.go:Metrics]`: Prometheus metrics container holding a dedicated registry and bounded-cardinality MCP, HTTP, and skills metrics, with methods `.Registry()`, `.ObserveMCPRequest(method, errCode string, duration time.Duration)`, `.ObserveHTTPResponseBytes(n int64)`, and `.SetSkillsCounts(loaded int, quarantined map[skills.QuarantineReason]int)`.
- `[metrics.go:Metrics.ObserveToolCall]`: `func (m *Metrics) ObserveToolCall(tool string, isError bool)` — increments `mcp_tool_calls_total` (caller clamps `tool`).
- `[metrics.go:NewMetrics]`: `func NewMetrics() *Metrics` — initializes and registers all metrics on a dedicated `*prometheus.Registry`.
- `[server.go:LargeReadThresholdBytes]`: Constant `256 << 10` (256 KiB) above which resource reads require a concurrency semaphore slot.
- `[server.go:CodeServerBusy]`: JSON-RPC error code `-32000` returned when a large read times out waiting for a semaphore slot.
- `[server.go:ResourceTemplateName]`, `[server.go:ResourceTemplateURI]`: Resource template constants (`"skill-resource"`, `"skill://{name}/{+path}"`).
- `[server.go:Options]`: Configuration struct (`Version`, `MaxConcurrentLargeReads`, `ReadSemaphoreTimeout`, `PageSize`, `Metrics`, `Logger`, `DisableCompatTools`).
- `[server.go:New]`: `func New(catalog *skills.Catalog, opts Options) (*mcp.Server, error)` — constructs and configures the `*mcp.Server` with SEP-2640 handlers and telemetry middleware.
- `[server.go:ClampMethod]`: `func ClampMethod(method string) string` — clamps unknown MCP method names to `"unknown"`.
- `[server.go:ErrorCode]`: `func ErrorCode(err error) string` — maps errors to bounded JSON-RPC error code label strings.
- `[server.go:EncodeCursor]`: `func EncodeCursor(offset int) string` — encodes a pagination offset cursor.
- `[tools.go:ToolListSkills]`, `[tools.go:ToolGetSkill]`, `[tools.go:ToolReadSkillFile]`: Compatibility tool names (`"list_skills"`, `"get_skill"`, `"read_skill_file"`).
- `[tools.go:ServerInstructions]`: Static `instructions` string returned in `initialize` when the tools are enabled.
- `[tools.go:ClampTool]`: `func ClampTool(tool string) string` — clamps tool names outside the three compatibility tools to `"unknown"`.
- `[tools.go:ListSkillsInput]`, `[tools.go:ListSkillsOutput]`, `[tools.go:ToolSkill]`, `[tools.go:GetSkillInput]`, `[tools.go:GetSkillOutput]`, `[tools.go:ReadSkillFileInput]`: Tool input and structured output types.
- `[types.go:ExtensionName]`: Constant `"io.modelcontextprotocol/skills"`.
- `[types.go:MethodSkillsList]`, `[types.go:MethodSkillsGet]`: JSON-RPC method constants (`"skills/list"`, `"skills/get"`).
- `[types.go:DefaultPageSize]`, `[types.go:DefaultTTLMs]`, `[types.go:CacheScopePublic]`, `[types.go:ResultTypeComplete]`: Protocol response constants (`25`, `60000`, `"public"`, `"complete"`).
- `[types.go:SkillsListParams]`, `[types.go:SkillsListResult]`, `[types.go:SkillsGetParams]`, `[types.go:SkillsGetResult]`, `[types.go:WireSkill]`, `[types.go:WireResource]`: SEP-2640 wire request/response types.

## Invariants
- `[server.go:New]` rejects a `nil` `*skills.Catalog` with error `"mcpserver: nil catalog"`.
- `[server.go:Options.setDefaults]` enforces defaults and bounds: `Version="dev"`, `MaxConcurrentLargeReads=2` (when `<= 0`), `ReadSemaphoreTimeout=5s` (when `<= 0`), `PageSize` clamped to `DefaultPageSize=25` (when `<= 0` or `> 25`), non-nil `Metrics` via `NewMetrics()`, and non-nil `Logger` via `slog.Default()`.
- `[server.go:ClampMethod]` bounds `mcp_method` label cardinality by mapping any method not in `[server.go:knownMethods]` (`initialize`, `server/discover`, `subscriptions/listen`, `notifications/initialized`, `notifications/cancelled`, `skills/list`, `skills/get`, `resources/read`, `resources/list`, `resources/templates/list`, `tools/list`, `tools/call`, `ping`) to `"unknown"`.
- `[server.go:ErrorCode]` bounds `jsonrpc_error_code` label values to `"none"` (`nil` err), `*jsonrpc.Error.Code` decimal string, or `jsonrpc.CodeInternalError` string.
- `[metrics.go:NewMetrics]` uses a dedicated `prometheus.Registry` with 6 registered metrics (`mcp_requests_total`, `mcp_request_duration_seconds`, `http_response_bytes`, `carton_skills_loaded`, `carton_skills_quarantined`, `mcp_tool_calls_total`) and pre-populates all `skills.AllQuarantineReasons` series to `0`.
- `[metrics.go:Metrics.SetSkillsCounts]` updates `carton_skills_quarantined` for every entry in `skills.AllQuarantineReasons` (missing map entries default to `0`).
- `[server.go:decodeCursor]` accepts only an empty string (offset `0`) or `base64.RawURLEncoding`-encoded non-negative integers; otherwise returns `jsonrpc.CodeInvalidParams`.
- `[server.go:handler.skillsList]` returns at most `opts.PageSize` (`<= 25`) skills per page, initializes `Skills` as a non-nil empty slice when `offset >= len(all)`, and sets `ResultType=ResultTypeComplete`, `TTLMs=DefaultTTLMs`, `CacheScope=CacheScopePublic`.
- `[server.go:toWire]` guarantees a non-nil `Frontmatter` map (substituting `map[string]any{}` when `SkillEntry.Frontmatter` is `nil`).
- `[server.go:handler.skillsGet]` requires non-nil params with non-empty `URI` and an existing catalog entry; otherwise returns `jsonrpc.CodeInvalidParams`.
- `[server.go:handler.readResource]` returns `mcp.ResourceNotFoundError(uri)` when the URI is missing from `ResourceByURI` or `ReadResource` returns `skills.ErrNotFound`, and enforces concurrency limit `MaxConcurrentLargeReads` with timeout `ReadSemaphoreTimeout` via `[server.go:handler.acquireLargeRead]` when `entry.Size > LargeReadThresholdBytes` (256 KiB), returning `jsonrpc.Error` `CodeServerBusy` (`-32000`) on timeout or context cancellation.
- `[server.go:New]` advertises the `tools` capability and `ServerInstructions` only when `Options.DisableCompatTools` is false; `resources/list` lists every healthy skill's `SKILL.md` (`mimeType: "text/markdown"`) regardless.
- `[server.go:handler.page]` is shared by `skills/list` and `list_skills`, and `[server.go:handler.readFile]` by `resources/read`, `get_skill`, and `read_skill_file`, so both surfaces apply the same cursor rules, exact-key lookup, and large-read semaphore.
- `[tools.go:handler.registerTools]` registers every tool with `ReadOnlyHint`, `IdempotentHint`, and `OpenWorldHint: false` annotations and static descriptions (no catalog content).
- Tool handlers return plain errors (sent as `CallToolResult` with `isError: true`): `"skill not found: <name>"`, `"file not found: <uri>"`, `"invalid cursor"`, `"server busy, retry"`; `[tools.go:toolError]` converts `*jsonrpc.Error` so it is never sent as a protocol error.
- `[server.go:handler.telemetry]` adds `tool_name` (clamped), `tool_is_error`, and `skill_name`/`skill_uri` from tool arguments to `tools/call` logs and calls `Metrics.ObserveToolCall`; a tool error is recorded as `jsonrpc_error_code="none"` in `mcp_requests_total`.
- `[server.go:truncate]` caps logged `skill_name`, `skill_uri`, `error`, and invalid-params URI substrings at `maxLogFieldLen` (`256` bytes).

## Side Effects
- `[metrics.go:NewMetrics]` allocates a `prometheus.Registry`, calls `MustRegister` (panicking on registration error), and initializes gauge series via `SetSkillsCounts(0, nil)`.
- `[metrics.go:Metrics.ObserveMCPRequest]`, `[metrics.go:Metrics.ObserveHTTPResponseBytes]`, and `[metrics.go:Metrics.SetSkillsCounts]` mutate Prometheus counters, histograms, and gauges.
- `[server.go:New]` constructs an `*mcp.Server` with SEP-2640 extension capability, attaches `[server.go:handler.telemetry]` receiving middleware, and registers `skills/list`, `skills/get`, the `skill://{name}/{+path}` resource template, one resource per skill entrypoint, and (unless disabled) the three compatibility tools.
- `[server.go:handler.telemetry]` emits Prometheus metrics via `Metrics.ObserveMCPRequest` and writes structured `slog` records (`Info` on success, `Warn` on error) via `Options.Logger`.
- `[server.go:handler.acquireLargeRead]` acquires/releases a slot on the `largeReads` semaphore channel and creates/stops a `time.Timer`.
- `[server.go:handler.readResource]` invokes `catalog.ReadResource` to read resource bytes from the underlying catalog.

## Verification
- Run: `go test ./internal/mcpserver/...`
- Run (all internal packages): `go test ./internal/...`
