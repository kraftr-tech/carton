# Carton: Tool Compatibility Layer for Non-SEP-2640 MCP Clients

*   **Author**: Cédric Moulard (`work@cedricmoulard.fr`)
*   **Status**: Proposed
*   **Date**: 2026-12-10
*   **Extends**: [Carton: Kubernetes MCP Skills Server & Operator (SEP-2640)](carton.md), section [4.B SEP-2640 Protocol Layer](carton.md#b-sep-2640-protocol-layer-internalmcpserver)

--------------------------------------------------------------------------------

## Overview

`carton-server` serves skills only through the SEP-2640 extension (`io.modelcontextprotocol/skills`): the custom methods `skills/list` and `skills/get`, and `resources/read` over `skill://` URIs. This document adds a **tool compatibility layer**: three read-only MCP tools (`list_skills`, `get_skill`, `read_skill_file`), a static server `instructions` string, and a non-empty `resources/list`. With these, MCP clients that do not implement SEP-2640 can discover and load the same catalog.

The SEP-2640 wire behavior defined in [carton.md](carton.md) does not change. The new tools are thin handlers over the same immutable `Catalog` and share its code paths.

## The Problem

SEP-2640 is a Beta extension. Many MCP clients only consume core primitives: after `initialize` they call `tools/list` (and sometimes `resources/list` or `prompts/list`), and never send a custom method such as `skills/list`.

Today `carton-server`:

*   advertises only the `resources` capability and the SEP-2640 extension, with no `tools`;
*   returns an empty `resources/list` (by design in [carton.md](carton.md), since clients were expected to discover files through `skills/list`);
*   sends no `instructions` in `initialize`.

So a client without SEP-2640 sees a server with nothing to offer. **T3 Code**, for example, drops an MCP server that exposes no tools: the server never shows up in its MCP server list, and `skills/list` is never called. The catalog is unreachable from that client even though the server works.

## Goals

*   **Reach clients without SEP-2640**: Any MCP client that supports tools can discover a catalog's skills, load a skill's `SKILL.md`, and read its supporting files.
*   **Single source of truth**: Tools reuse the SEP-2640 handlers' lookup, pagination, digest, and large-read logic. The two surfaces cannot disagree on what the catalog contains.
*   **Stable, small context cost**: Tool definitions and `instructions` are static and do not grow with the catalog. Skill bodies enter the model context only when a skill is loaded.
*   **No SEP-2640 regression**: `skills/list`, `skills/get`, `resources/read` and the extension capability behave exactly as before.

## Non-Goals

*   **Running skill content**: The tools only read the catalog. The server still never executes scripts or tools bundled inside a skill (see [carton.md Non-Goals](carton.md#non-goals)).
*   **Prompts**: Exposing each skill as an MCP prompt (slash command) is out of scope here (see [Alternative B](#alternative-b-one-mcp-prompt-per-skill)).
*   **Change notifications**: The catalog is immutable per pod and the transport is stateless, so `notifications/tools/list_changed` and `notifications/resources/list_changed` are not sent.
*   **Operator changes**: The operator, CRDs, and pod spec are unchanged: the new server flag defaults to on, so the operator does not need to pass it.

## Design

### 1. Capability Negotiation

`initialize` advertises:

*   `resources` (unchanged);
*   `tools` (new, unless `--compat-tools=false`);
*   extension `io.modelcontextprotocol/skills` (unchanged);
*   `instructions` (new, unless `--compat-tools=false`), a short static string:

    > This server distributes Agent Skills. Call `list_skills` to discover them, call `get_skill` with a skill name before following its workflow, and use `read_skill_file` for files the skill references.

The `instructions` text does not list skills, so it stays the same across catalogs, replicas, and rollouts.

### 2. Tools

All three tools are registered with `mcp.AddTool` and typed input/output structs. Their names, descriptions, and input schemas never embed catalog content, so `tools/list` is small and identical across replicas. Every tool carries:

```json
"annotations": { "readOnlyHint": true, "idempotentHint": true, "openWorldHint": false }
```

so clients can auto-approve calls.

| Tool | Input | Result | Shared logic |
|---|---|---|---|
| `list_skills` | `{ cursor?: string }` | `{ skills: [{ name, description, uri }], nextCursor? }` | `skills/list` cursor encoding and page size (`25`) |
| `get_skill` | `{ name: string }` | `{ name, uri, content, resources: [{ uri, size, digest }] }` | `Catalog.GetByURI` + `Catalog.ReadResource` |
| `read_skill_file` | `{ uri: string }` | file contents | `resources/read` lookup and large-read semaphore |

#### `list_skills`

Returns one page of skills, sorted by name. Each entry has `name` and `description` (from `SKILL.md` frontmatter) and `uri` (`skill://<name>/SKILL.md`). `nextCursor` is set when more skills remain. The result carries the object in `structuredContent` and the same JSON in one `text` content block, for clients that ignore structured output.

Only names, descriptions, and URIs are returned: with `maxSkills <= 50` and descriptions capped at 1,024 runes, one page stays bounded.

#### `get_skill`

Takes the skill's `frontmatter.name` (the `skill://` authority), not a URI, because a name is what the model sees in `list_skills` and in the user's request. Returns:

*   a `text` content block with the full `SKILL.md` (frontmatter included), followed by the list of the skill's files (`uri`, `size`, `digest`);
*   `structuredContent` with `{ name, uri, content, resources[] }`.

One call is enough for the model to start the skill's workflow.

#### `read_skill_file`

Takes a `skill://<name>/<relpath>` URI and resolves it through the same exact-key lookup as `resources/read` (no path joining; traversal URIs are unknown keys). Files larger than `256 KiB` acquire a slot from the same large-read semaphore (`--max-concurrent-large-reads`, 5 s timeout), so tool reads and `resources/read` share one concurrency budget.

*   Text files return a `text` content block.
*   Binary files return a `resource` content block (embedded resource with `uri`, `mimeType`, and base64 `blob`).

#### Errors

Errors the model can act on are returned as a `CallToolResult` with `isError: true` and a short message, so the model sees them instead of the client swallowing a protocol error:

| Case | Message |
|---|---|
| Unknown skill name | `skill not found: <name>` |
| Unknown, quarantined, or traversal URI | `file not found: <uri>` |
| Malformed cursor | `invalid cursor` |
| Large-read semaphore saturated | `server busy, retry` |

Arguments that fail the input schema (missing `name`, wrong type) are also returned as `isError: true` by `go-sdk`'s `mcp.AddTool`. Calling an unknown tool stays a JSON-RPC error. User-controlled values in messages are truncated to 256 bytes, like the existing handlers.

### 3. `resources/list`

`resources/list` returns one entry per healthy skill's entrypoint, sorted by name:

```json
{ "uri": "skill://sql-review/SKILL.md", "name": "sql-review",
  "description": "<frontmatter.description>", "mimeType": "text/markdown", "size": 1234 }
```

Each `SKILL.md` is registered with `s.AddResource` using the existing read handler. Supporting files stay out of the listing (up to `50 × 512` entries would be noise); clients reach them through `skills/get`, `get_skill`, or the `skill://{name}/{+path}` template. Resource-aware clients without SEP-2640 can then attach a skill from their resource picker.

This entry is not gated by `--compat-tools`: it is cheap, read-only, and helps every client.

### 4. Configuration

*   `carton-server` flag `--compat-tools` (bool, default `true`). `--compat-tools=false` removes the three tools, the `tools` capability, and `instructions`, restoring the previous `initialize` and `tools/list` behavior.
*   `mcpserver.Options` gains `DisableCompatTools bool`, so the zero value keeps the tools on.
*   The operator does not pass the flag; every catalog gets the tools by default.

### 5. Telemetry

*   `tools/list` and `tools/call` join the `mcp_method` allowlist (today they would be counted as `"unknown"`).
*   `tools/call` log records add `tool_name` (clamped to `list_skills`, `get_skill`, `read_skill_file`, else `"unknown"`) and `tool_is_error`, and fill `skill_name` / `skill_uri` from the tool arguments.
*   New counter `mcp_tool_calls_total{tool, is_error}` with the same clamping. A tool error with `isError: true` is a successful JSON-RPC call, so `mcp_requests_total` records it with `jsonrpc_error_code="none"`; this counter is where tool-level failures show up.

## Alternatives Considered

### Alternative A: SEP-2640 Only (Status Quo)

*   **Pros**: Minimal server surface; one protocol to maintain.
*   **Cons**: Clients without the extension see no tools and no resources; T3 Code drops the server entirely.
*   **Reason for Rejection**: Carton must work with the clients developers use today, not only once SEP-2640 is widely adopted.

### Alternative B: One MCP Prompt per Skill

*   **Pros**: Prompts surface as slash commands, which suits workflows a human starts on purpose.
*   **Cons**: The model cannot invoke a prompt on its own, and clients that require at least one tool still drop the server.
*   **Reason for Rejection**: Does not fix the reported problem. Can be added later on top of the tools.

### Alternative C: Embedding the Catalog in a Tool Description

A single `load_skill` tool whose description lists every skill, like a client-side built-in skill tool.

*   **Pros**: The model sees every skill without a discovery call.
*   **Cons**: Costs up to `50 × 1,024` runes of descriptions on every turn; makes `tools/list` differ between old and new replicas during a rollout; needs `notifications/tools/list_changed`, which stateless HTTP cannot push.
*   **Reason for Rejection**: A paginated `list_skills` keeps the per-turn cost fixed and the tool list stable.

### Alternative D: Separate Adapter (Sidecar or Gateway)

A process that exposes tools and translates them to SEP-2640 calls against `carton-server`.

*   **Pros**: Keeps `carton-server` a pure SEP-2640 implementation.
*   **Cons**: Adds a hop, an image, probes, and a second place to enforce limits, for three thin handlers over an in-memory catalog.
*   **Reason for Rejection**: The cost is out of proportion to the feature.

## Non-Functional Requirements

*   **Security**: Tools are read-only, take no filesystem paths (only names and `skill://` URIs resolved by exact key), and inherit the existing `Origin` check, request-body limit, and in-flight semaphore of the `/mcp` listener.
*   **Performance & memory**: Large tool reads share the `2`-slot large-read semaphore with `resources/read`, so the peak-memory bound in [carton.md](carton.md#performance-memory--llm-token-economics) still holds.
*   **LLM token economics**: `tools/list` plus `instructions` is a fixed, small cost per session. `list_skills` returns at most 25 skills per page, and skill bodies are loaded only by `get_skill`.
*   **Rollout & version skew**: Tool definitions are identical across versions that have the layer. During the rollout that introduces it, a client may hit an old replica on `tools/call` and get "unknown tool"; the next `tools/list` or retry lands on a new replica once the rollout converges, as described for `skill://` reads in the [README](../../README.md).

## Detailed Implementation Plan

### Target Files to Create/Modify

#### 1. `internal/mcpserver/tools.go` (`Create`)

*   Constants `ToolListSkills`, `ToolGetSkill`, `ToolReadSkillFile` and `ServerInstructions`.
*   Input/output structs: `ListSkillsInput{Cursor}`, `ListSkillsOutput{Skills, NextCursor}`, `GetSkillInput{Name}`, `GetSkillOutput{Name, URI, Content, Resources}`, `ReadSkillFileInput{URI}`.
*   `(*handler).registerTools(s *mcp.Server)` calling `mcp.AddTool` for each tool with the read-only annotations.
*   Handlers built on shared helpers extracted from `server.go` (page slicing, skill lookup by name, guarded file read), mapping not-found, invalid-cursor, and busy cases to `CallToolResult{IsError: true}`.

#### 2. `internal/mcpserver/server.go` (`Modify`)

*   `Options.DisableCompatTools bool`.
*   In `New`: set `caps.Tools` and `ServerOptions.Instructions` and call `registerTools` unless disabled; register each `SKILL.md` with `s.AddResource`.
*   Extract the shared helpers used by both the SEP-2640 handlers and the tools.
*   Add `tools/list` and `tools/call` to `knownMethods`; extract `tool_name` and skill fields from `*mcp.CallToolParamsRaw` in `telemetry`.

#### 3. `internal/mcpserver/metrics.go` (`Modify`)

*   Add `mcp_tool_calls_total` (`CounterVec`: `tool`, `is_error`) and `ObserveToolCall(tool string, isError bool)`.

#### 4. `internal/mcpserver/tools_test.go` (`Create`) and `server_test.go` (`Modify`)

Using `mcp.NewInMemoryTransports()`:

*   `initialize` advertises `tools` and `instructions`; neither is present with `DisableCompatTools`.
*   `tools/list` returns exactly the three tools with read-only annotations, and none when disabled.
*   `list_skills`: empty catalog, multi-page traversal matching `skills/list`, invalid cursor → `isError`.
*   `get_skill`: `SKILL.md` text and file list; unknown and quarantined names → `isError`.
*   `read_skill_file`: text, binary (embedded `blob`), traversal URI → `isError`, large-read saturation → `isError` while small reads proceed.
*   `resources/list` lists one `SKILL.md` per healthy skill and none for quarantined skills (replacing the current "empty list" assertion).
*   Telemetry: `tools/call` not clamped to `"unknown"`, `tool_name` clamping, `mcp_tool_calls_total`.

#### 5. `cmd/server/main.go` and `main_test.go` (`Modify`)

*   Flag `--compat-tools` (default `true`) passed to `mcpserver.Options`; flag parsing test.

#### 6. Documentation (`Modify`)

*   `internal/mcpserver/README.md`: interface, invariants, and metrics list.
*   `README.md` "Connecting Claude Code": generalize to any MCP client and mention the tools and `--compat-tools`.
*   `docs/local-kind.md`: add `tools/list` and `tools/call` `curl` examples and a T3 Code check.

### Verification Plan

*   **Unit tests**: `task test`, with `>= 80%` statement coverage on `internal/mcpserver` kept.
*   **Lint**: `go vet ./...` and `task lint` with zero findings.
*   **Local smoke test** (`docs/local-kind.md`): `curl` `initialize`, `tools/list`, and `tools/call` for each tool against a port-forwarded catalog; then `skills/list` to confirm SEP-2640 is unchanged.
*   **Client check**: Register the endpoint in T3 Code and in Claude Code. Confirm the server is listed with its three tools, that the model calls `list_skills` then `get_skill` when asked to use a skill, and that `read_skill_file` reads a supporting file.
