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

package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

// SEP-2640 protocol constants.
const (
	// ExtensionName is the SEP-2640 capability key advertised in initialize.
	ExtensionName = "io.modelcontextprotocol/skills"
	// MethodSkillsList is the SEP-2640 list method.
	MethodSkillsList = "skills/list"
	// MethodSkillsGet is the SEP-2640 get method.
	MethodSkillsGet = "skills/get"

	// DefaultPageSize is the hard cap on skills/list page size.
	DefaultPageSize = 25
	// DefaultTTLMs is the cache TTL hint returned on skills results.
	DefaultTTLMs = 60000
	// CacheScopePublic marks skills results as shareable across clients.
	CacheScopePublic = "public"
	// ResultTypeComplete marks a result as final (no further input required).
	ResultTypeComplete = "complete"
)

// SkillsListParams are the params of skills/list.
type SkillsListParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

// SkillsListResult is the result of skills/list.
type SkillsListResult struct {
	mcp.ResultBase
	ResultType string      `json:"resultType"`
	Skills     []WireSkill `json:"skills"`
	NextCursor string      `json:"nextCursor,omitempty"`
	TTLMs      int64       `json:"ttlMs"`
	CacheScope string      `json:"cacheScope"`
}

// SkillsGetParams are the params of skills/get.
type SkillsGetParams struct {
	mcp.ParamsBase
	URI string `json:"uri"`
}

// SkillsGetResult is the result of skills/get.
type SkillsGetResult struct {
	mcp.ResultBase
	ResultType string    `json:"resultType"`
	Skill      WireSkill `json:"skill"`
	TTLMs      int64     `json:"ttlMs"`
	CacheScope string    `json:"cacheScope"`
}

// WireSkill is the SEP-2640 wire representation of a skill.
type WireSkill struct {
	URI         string         `json:"uri"`
	Frontmatter map[string]any `json:"frontmatter"`
	Resources   []WireResource `json:"resources"`
}

// WireResource is the SEP-2640 wire representation of a skill file.
type WireResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}
