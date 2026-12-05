# httpserver (`internal/httpserver`)

## Overview
Package `httpserver` constructs two isolated HTTP servers: an `AdminServer` exposing `/healthz`, `/readyz`, and `/metrics` endpoints with atomic readiness toggling, and an MCP Streamable HTTP `*http.Server` mounted at `/mcp` in stateless JSON-response mode. It wraps the MCP transport handler with structured access logging, response byte-count telemetry, `Origin` header rejection, and bounded in-flight concurrency limiting.

## Interface
- `[server.go:MCPPath]`: Constant `"/mcp"` specifying the Streamable HTTP endpoint path.
- `[server.go:MaxRequestBodyBytes]`: Constant `1 << 20` (1 MiB) limiting incoming MCP request body size.
- `[server.go:DefaultMaxInFlight]`: Constant `16` used as the default concurrent in-flight MCP request cap.
- `[server.go:AdminServer]`: Admin HTTP server wrapper exposing `.Handler()`, `.SetReady(ready bool)`, `.ListenAndServe()`, `.Serve(ln net.Listener)`, and `.Shutdown(ctx context.Context)`.
- `[server.go:NewAdminServer]`: `func NewAdminServer(addr string, m *mcpserver.Metrics) *AdminServer` — constructs the admin server with health, readiness, and Prometheus metrics routes.
- `[server.go:MCPConfig]`: `type MCPConfig struct { MaxInFlight int }` — configuration for the MCP HTTP server.
- `[server.go:NewMCPServer]`: `func NewMCPServer(addr string, mcpSrv *mcp.Server, cfg MCPConfig, m *mcpserver.Metrics, logger *slog.Logger) *http.Server` — builds the hardened MCP Streamable HTTP server.

## Invariants
- `[server.go:NewAdminServer]` registers `GET /healthz` (`200` `"ok\n"`), `GET /readyz` (`503` `"not ready"` when `!a.ready.Load()`, else `200` `"ok\n"`), and `GET /metrics` (via `promhttp.HandlerFor(m.Registry(), promhttp.HandlerOpts{})`).
- `[server.go:AdminServer.ready]` is an `atomic.Bool` defaulting to `false`, so `/readyz` returns `503` until `SetReady(true)` is called.
- `[server.go:NewAdminServer]` configures admin `http.Server` timeouts: `ReadHeaderTimeout=5s`, `ReadTimeout=15s`, `WriteTimeout=15s`, `IdleTimeout=60s`.
- `[server.go:NewMCPServer]` defaults `cfg.MaxInFlight <= 0` to `DefaultMaxInFlight` (`16`) and `nil` `logger` to `slog.Default()`.
- `[server.go:NewMCPServer]` mounts `mcp.NewStreamableHTTPHandler` at `MCPPath` (`"/mcp"`) with `Stateless=true`, `JSONResponse=true`, and `MaxRequestBodyBytes=MaxRequestBodyBytes` (`1 << 20`).
- `[server.go:NewMCPServer]` applies middleware outermost-first in order: `accessLog` -> `rejectOrigin` -> `limitInFlight` -> `mux`.
- `[server.go:NewMCPServer]` configures MCP `http.Server` timeouts: `ReadHeaderTimeout=5s`, `ReadTimeout=30s`, `WriteTimeout=60s`, `IdleTimeout=120s`.
- `[server.go:rejectOrigin]` rejects any HTTP request with a non-empty `Origin` header using `403 Forbidden` (`"Forbidden: Origin header not allowed"`).
- `[server.go:limitInFlight]` enforces a bounded channel semaphore of size `maxInFlight` (releasing via `defer`) and immediately rejects excess requests with `503 Service Unavailable` and header `Retry-After: 1`.
- `[server.go:countingWriter]` initializes status to `http.StatusOK` in `accessLog` and exposes `Unwrap() http.ResponseWriter` for `http.ResponseController`.

## Side Effects
- `[server.go:AdminServer.SetReady]` mutates the atomic readiness flag `a.ready` via `atomic.Bool.Store`.
- `[server.go:AdminServer.ListenAndServe]` and `[server.go:AdminServer.Serve]` bind/accept connections and serve HTTP traffic on the underlying `http.Server` until `Shutdown`.
- `[server.go:AdminServer.Shutdown]` gracefully shuts down the underlying admin `http.Server`.
- `[server.go:accessLog]` calls `m.ObserveHTTPResponseBytes(cw.bytes)` and emits structured `slog.LevelInfo` `"http request"` logs (`http_method`, `http_path`, `http_status`, `duration_ms`, `response_bytes`, `user_agent`) on every request.
- `[server.go:limitInFlight]` emits `slog.LevelWarn` `"rejecting request: in-flight limit reached"` logs and writes the `Retry-After: 1` response header when concurrency capacity is full.

## Verification
- Run: `go test ./internal/httpserver/...`
- Run (all internal packages): `go test ./internal/...`
