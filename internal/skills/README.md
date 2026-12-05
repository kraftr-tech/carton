# skills (`internal/skills`)

## Overview
Package `skills` implements the filesystem loader, security and resource-limit validator, and in-memory `Catalog` for SEP-2640 skill directories mounted under a root directory. It indexes valid skills and their SHA-256/MIME-typed resources under `skill://` URIs, quarantines invalid or colliding skill mounts, and retains `*os.Root`-confined directory handles for safe runtime resource reads.

## Interface
- `[types.go:MaxFilesPerSkill]`, `[types.go:MaxBytesPerSkill]`, `[types.go:MaxVisitedEntriesPerSkill]`, `[types.go:MaxDirDepth]`, `[types.go:MaxDescriptionLen]`, `[types.go:MaxNameLen]`: Resource and manifest bounds (`512`, `16 << 20`, `2048`, `32`, `1024`, `64`).
- `[types.go:SkillManifest]`, `[types.go:URIScheme]`: Manifest filename (`"SKILL.md"`) and URI scheme (`"skill"`).
- `[types.go:QuarantineReason]`, `[types.go:ReasonInvalidSkill]`, `[types.go:ReasonLimitExceeded]`, `[types.go:ReasonNameCollision]`, `[types.go:ReasonIOError]`, `[types.go:AllQuarantineReasons]`: Quarantine reason enum and canonical reason list.
- `[types.go:SubReasonSymlinkEscape]`, `[types.go:SubReasonNonRegularFile]`, `[types.go:SubReasonMissingSkillMD]`, `[types.go:SubReasonBinarySkillMD]`, `[types.go:SubReasonInvalidFrontmatter]`, `[types.go:SubReasonMaxFilesExceeded]`, `[types.go:SubReasonMaxSizeExceeded]`, `[types.go:SubReasonMaxEntriesExceeded]`, `[types.go:SubReasonMaxDepthExceeded]`, `[types.go:SubReasonNameCollision]`, `[types.go:SubReasonIOError]`: Granular quarantine sub-reason constants.
- `[types.go:ErrNotFound]`: Sentinel error returned when a resource URI is not present in the catalog.
- `[types.go:SkillEntry]`, `[types.go:ResourceEntry]`, `[types.go:QuarantinedSkill]`: Indexed skill, resource metadata, and quarantine record structs.
- `[types.go:Catalog]`: Skill catalog with methods `.List()`, `.GetByURI(uri string)`, `.ResourceByURI(uri string)`, `.ReadResource(uri string)`, `.Quarantined()`, and `.Close()`.
- `[loader.go:LoadDir]`: `func LoadDir(rootDir string) (*Catalog, error)` — scans `rootDir` and returns an indexed `*Catalog`.
- `[loader.go:ResourceURI]`: `func ResourceURI(name, relPath string) string` — builds canonical `skill://{name}/{relPath}` URIs.

## Invariants
- `[loader.go:LoadDir]` returns an empty `Catalog` with `nil` error when `rootDir` does not exist (`fs.ErrNotExist`); non-directory, non-symlink top-level entries are ignored, while top-level symlinks are quarantined with `ReasonInvalidSkill` / `SubReasonSymlinkEscape`.
- `[loader.go:LoadDir]` detects `frontmatter.name` collisions across healthy mounts, quarantines every colliding member with `ReasonNameCollision` / `SubReasonNameCollision`, and closes their `*os.Root` handles.
- `[loader.go:LoadDir]` sorts healthy skills by `Name`, quarantined skills by `MountName`, and each skill's `Resources` by `URI`; `Catalog.List` and `Catalog.Quarantined` return cloned slices (`[types.go:Catalog.List]`, `[types.go:Catalog.Quarantined]`, `[loader.go:indexSkill]`).
- `[loader.go:indexSkill]` enforces per-skill traversal ceilings: `<= MaxVisitedEntriesPerSkill` (`2048`) entries, `<= MaxDirDepth` (`32`) `'/'` separators in `relPath`, `<= MaxFilesPerSkill` (`512`) regular files, and `<= MaxBytesPerSkill` (`16 MiB`) cumulative file bytes (`[loader.go:inspectFile]`).
- `[loader.go:indexSkill]` quarantines all symlinks (in-tree or escaping/dangling/cyclic) and all non-regular, non-directory filesystem entries inside a skill directory (`[loader.go:inspectFile]`).
- `[loader.go:scanSkill]` and `[types.go:Catalog.ReadResource]` confine directory indexing and runtime resource reads to each skill directory via `*os.Root`.
- `[loader.go:indexSkill]` requires `SkillManifest` (`"SKILL.md"`) at each skill's root and requires it to be valid UTF-8 text without NUL bytes (`[loader.go:inspectFile]`).
- `[loader.go:parseManifest]` requires `SKILL.md` to start at byte `0` with a `'---'`-delimited YAML frontmatter block, decode to a non-nil map with string-only keys and JSON-serializable values, have a non-empty `name` `<= MaxNameLen` (`64`) matching `^[a-z0-9]+(-[a-z0-9]+)*$`, and have a non-whitespace `description` `<= MaxDescriptionLen` (`1024`) runes (`[loader.go:splitFrontmatter]`, `[loader.go:checkStringKeys]`, `[loader.go:nameRE]`).
- `[loader.go:detectMIME]` classifies files containing NUL (`0`) or invalid UTF-8 bytes as `IsText=false` and downgrades `text/*` or `textApplicationTypes` MIME types to `application/octet-stream` (`[loader.go:inspectFile]`, `[loader.go:textApplicationTypes]`).
- `[loader.go:ResourceURI]` constructs resource URIs with scheme `URIScheme` (`"skill"`), authority `name`, and `'/'` + percent-encoded path segments.

## Side Effects
- `[loader.go:init]` registers MIME extension mappings (`.md`, `.yaml`, `.yml`, `.json`, `.txt`, `.sh`, `.py`, `.sql`, `.toml`, `.xml`, `.csv`) via `mime.AddExtensionType` at package initialization, panicking on error.
- `[loader.go:LoadDir]` reads `rootDir` and recursively walks, stats, and reads files in each immediate subdirectory via `os.OpenRoot`, retaining one open `*os.Root` handle per healthy skill until `Catalog.Close` is called (`[loader.go:scanSkill]`, `[loader.go:indexSkill]`, `[loader.go:inspectFile]`, `[types.go:Catalog.Close]`).
- `[types.go:Catalog.ReadResource]` performs filesystem reads through the skill's retained `*os.Root` handle.

## Verification
- Run: `go test ./internal/skills/...`
- Run (all internal packages): `go test ./internal/...`
