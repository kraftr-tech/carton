/*
Copyright 2026 Kraftr.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package skills indexes SEP-2640 skill directories mounted under a root
// directory into an immutable, validated Catalog.
package skills

import (
	"errors"
	"fmt"
	"os"
	"slices"
)

// Traversal and size ceilings enforced per mounted skill directory.
const (
	// MaxFilesPerSkill is the maximum number of regular files (including SKILL.md).
	MaxFilesPerSkill = 512
	// MaxBytesPerSkill is the maximum cumulative uncompressed size (including SKILL.md).
	MaxBytesPerSkill = 16 << 20
	// MaxVisitedEntriesPerSkill bounds the number of filesystem entries walked,
	// preventing empty-directory startup DoS.
	MaxVisitedEntriesPerSkill = 2048
	// MaxDirDepth is the maximum number of "/" separators in any relative path.
	MaxDirDepth = 32
	// MaxDescriptionLen is the maximum rune length of frontmatter.description.
	MaxDescriptionLen = 1024
	// MaxNameLen is the maximum length of frontmatter.name.
	MaxNameLen = 64
	// SkillManifest is the required manifest file at the root of every skill.
	SkillManifest = "SKILL.md"
	// URIScheme is the URI scheme used for skill resources.
	URIScheme = "skill"
)

// QuarantineReason is a coarse, bounded-cardinality quarantine category used as
// a Prometheus label value.
type QuarantineReason string

// Coarse quarantine reasons.
const (
	ReasonInvalidSkill  QuarantineReason = "invalid_skill"
	ReasonLimitExceeded QuarantineReason = "limit_exceeded"
	ReasonNameCollision QuarantineReason = "name_collision"
	ReasonIOError       QuarantineReason = "io_error"
)

// AllQuarantineReasons lists every QuarantineReason, used to zero-initialize metrics.
var AllQuarantineReasons = []QuarantineReason{
	ReasonInvalidSkill,
	ReasonLimitExceeded,
	ReasonNameCollision,
	ReasonIOError,
}

// Granular diagnostic sub-reasons, emitted in structured logs only.
const (
	SubReasonSymlinkEscape      = "symlink_escape"
	SubReasonNonRegularFile     = "non_regular_file"
	SubReasonMissingSkillMD     = "missing_skill_md"
	SubReasonBinarySkillMD      = "binary_skill_md"
	SubReasonInvalidFrontmatter = "invalid_frontmatter"
	SubReasonMaxFilesExceeded   = "max_files_exceeded"
	SubReasonMaxSizeExceeded    = "max_size_exceeded"
	SubReasonMaxEntriesExceeded = "max_entries_exceeded"
	SubReasonMaxDepthExceeded   = "max_depth_exceeded"
	SubReasonNameCollision      = "name_collision"
	SubReasonIOError            = "io_error"
)

// ErrNotFound is returned by Catalog.ReadResource for unknown URIs.
var ErrNotFound = errors.New("skills: resource not found")

// SkillEntry describes a healthy, served skill.
type SkillEntry struct {
	// MountName is the directory name under the skills root (Skill.metadata.name).
	MountName string
	// Name is frontmatter.name, the URI authority.
	Name        string
	Description string
	// Frontmatter holds every parsed frontmatter key (JSON-serializable).
	Frontmatter map[string]any
	// URI is skill://<name>/SKILL.md.
	URI string
	// Resources lists every file of the skill (including SKILL.md), sorted by URI.
	Resources []ResourceEntry
}

// ResourceEntry describes one file inside a skill.
type ResourceEntry struct {
	URI      string
	RelPath  string
	SHA256   string
	Size     int64
	MIMEType string
	IsText   bool
}

// QuarantinedSkill describes a mounted directory excluded from the catalog.
type QuarantinedSkill struct {
	MountName string
	Reason    QuarantineReason
	SubReason string
	Detail    string
}

type resourceRef struct {
	entry ResourceEntry
	mount string
}

// Catalog is an immutable snapshot of indexed skills. It retains one *os.Root
// per healthy skill for runtime reads; call Close to release them.
type Catalog struct {
	skills      []SkillEntry
	byURI       map[string]int
	resources   map[string]resourceRef
	roots       map[string]*os.Root
	quarantined []QuarantinedSkill
}

func emptyCatalog() *Catalog {
	return &Catalog{
		skills:      []SkillEntry{},
		byURI:       map[string]int{},
		resources:   map[string]resourceRef{},
		roots:       map[string]*os.Root{},
		quarantined: []QuarantinedSkill{},
	}
}

// List returns the healthy skills sorted by Name.
func (c *Catalog) List() []SkillEntry {
	return slices.Clone(c.skills)
}

// GetByURI returns the skill whose manifest URI (skill://<name>/SKILL.md) is uri.
func (c *Catalog) GetByURI(uri string) (SkillEntry, bool) {
	i, ok := c.byURI[uri]
	if !ok {
		return SkillEntry{}, false
	}
	return c.skills[i], true
}

// ResourceByURI returns the resource metadata for an exact URI.
func (c *Catalog) ResourceByURI(uri string) (ResourceEntry, bool) {
	ref, ok := c.resources[uri]
	return ref.entry, ok
}

// ReadResource reads the bytes of a resource through its skill's *os.Root.
func (c *Catalog) ReadResource(uri string) ([]byte, error) {
	ref, ok := c.resources[uri]
	if !ok {
		return nil, ErrNotFound
	}
	root, ok := c.roots[ref.mount]
	if !ok {
		return nil, ErrNotFound
	}
	data, err := root.ReadFile(ref.entry.RelPath)
	if err != nil {
		return nil, fmt.Errorf("skills: reading %s: %w", uri, err)
	}
	return data, nil
}

// Quarantined returns the quarantined directories sorted by MountName.
func (c *Catalog) Quarantined() []QuarantinedSkill {
	return slices.Clone(c.quarantined)
}

// Close releases every retained *os.Root handle.
func (c *Catalog) Close() error {
	var errs []error
	for name, r := range c.roots {
		if err := r.Close(); err != nil {
			errs = append(errs, err)
		}
		delete(c.roots, name)
	}
	return errors.Join(errs...)
}
