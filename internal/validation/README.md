# validation (`internal/validation`)

## Overview
Package `validation` defines the compact JSON report that the `carton-server validate` subcommand writes to its termination message in a `carton-operator` skill validation `Job`, and that the operator reads back from the Job pod's `status.containerStatuses` to record the outcome of one `(Skill, version)` on `Skill.status.versions`. It is the only contract between the two binaries for validation results; neither side contacts the other over the network.

## Interface
- `[report.go:Version]`: Report schema version (`1`), written as `"v"`.
- `[report.go:MaxEncodedBytes]`, `[report.go:MaxDetailBytes]`, `[report.go:MaxErrorBytes]`: Size bounds (`4096` encoded bytes, the kubelet per-container termination message limit; `512` bytes per quarantine detail; `1024` bytes for the loader error).
- `[report.go:Quarantined]`: One quarantined mount (`mount`, `reason`, optional `detail`).
- `[report.go:Loaded]`: One healthy mount (`mount`, and `name`, the `SKILL.md` `frontmatter.name`).
- `[report.go:Report]`: `Loaded` (count), `Skills` (healthy mounts sorted by name), `Quarantined`, `QuarantinedCount` and optional `Error` (set when the skills directory could not be indexed at all).
- `[report.go:Encode]`: `func Encode(r Report) ([]byte, error)` — marshals a bounded report.
- `[report.go:Decode]`: `func Decode(data string) (Report, error)` — parses a report written by `Encode`.

## Invariants
- `[report.go:Encode]` always sets `V = Version`, raises `QuarantinedCount` to at least `len(Quarantined)`, truncates `Detail` and `Error` on a UTF-8 rune boundary with a trailing `…`, and drops trailing `Quarantined` entries, then trailing `Skills` entries, until the output fits `MaxEncodedBytes`; `QuarantinedCount` and `Loaded` keep the original totals so readers can report dropped entries.
- `[report.go:Decode]` rejects invalid JSON and any `V != Version`, and raises `QuarantinedCount` to at least `len(Quarantined)` and `Loaded` to at least `len(Skills)`.

## Side Effects
- None: the package is pure encoding and decoding.

## Verification
- Run: `go test ./internal/validation/...`
