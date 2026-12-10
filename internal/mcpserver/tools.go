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

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kraftr-tech/carton/internal/skills"
)

// Compatibility tools exposing the catalog to MCP clients without SEP-2640
// support (see docs/designs/compat-tools.md).
const (
	// ToolListSkills lists the skills of the catalog, one page at a time.
	ToolListSkills = "list_skills"
	// ToolGetSkill returns a skill's SKILL.md and its file list.
	ToolGetSkill = "get_skill"
	// ToolReadSkillFile reads one skill file by skill:// URI.
	ToolReadSkillFile = "read_skill_file"

	// ServerInstructions is returned in initialize when the tools are enabled.
	ServerInstructions = "This server distributes Agent Skills. Call `list_skills` to discover them, " +
		"call `get_skill` with a skill name before following its workflow, " +
		"and use `read_skill_file` for files the skill references."

	toolUnknown = "unknown"
)

var knownTools = map[string]bool{ToolListSkills: true, ToolGetSkill: true, ToolReadSkillFile: true}

// ClampTool maps tool to itself if it is a compatibility tool, else "unknown".
func ClampTool(tool string) string {
	if knownTools[tool] {
		return tool
	}
	return toolUnknown
}

// ListSkillsInput is the input of list_skills.
type ListSkillsInput struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"opaque cursor from a previous nextCursor; omit for the first page"`
}

// ToolSkill is one skill in the list_skills result.
type ToolSkill struct {
	Name        string `json:"name" jsonschema:"skill name, to pass to get_skill"`
	Description string `json:"description" jsonschema:"what the skill does and when to use it"`
	URI         string `json:"uri" jsonschema:"skill:// URI of the skill's SKILL.md"`
}

// ListSkillsOutput is the structured result of list_skills.
type ListSkillsOutput struct {
	Skills     []ToolSkill `json:"skills"`
	NextCursor string      `json:"nextCursor,omitempty" jsonschema:"pass to list_skills to get the next page"`
}

// GetSkillInput is the input of get_skill.
type GetSkillInput struct {
	Name string `json:"name" jsonschema:"skill name, as returned by list_skills"`
}

// GetSkillOutput is the structured result of get_skill.
type GetSkillOutput struct {
	Name      string         `json:"name"`
	URI       string         `json:"uri"`
	Content   string         `json:"content" jsonschema:"full SKILL.md, frontmatter included"`
	Resources []WireResource `json:"resources" jsonschema:"every file of the skill, SKILL.md included"`
}

// ReadSkillFileInput is the input of read_skill_file.
type ReadSkillFileInput struct {
	URI string `json:"uri" jsonschema:"skill://<name>/<path> URI from get_skill"`
}

func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	closed := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed}
}

func (h *handler) registerTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolListSkills,
		Description: "List the Agent Skills available on this server, with their name and description. Results are paginated: pass nextCursor back as cursor to get more.",
		Annotations: readOnlyAnnotations("List skills"),
	}, h.toolListSkills)
	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetSkill,
		Description: "Load an Agent Skill by name: returns its SKILL.md instructions and the list of its files. Call it before following the skill's workflow.",
		Annotations: readOnlyAnnotations("Get skill"),
	}, h.toolGetSkill)
	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolReadSkillFile,
		Description: "Read one file of an Agent Skill by its skill:// URI, as listed by get_skill.",
		Annotations: readOnlyAnnotations("Read skill file"),
	}, h.toolReadSkillFile)
}

// toolError turns err into a tool error (isError: true) that the model can
// see. A *jsonrpc.Error would otherwise be sent as a protocol error.
func toolError(err error) error {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == CodeServerBusy {
			return errors.New("server busy, retry")
		}
		return errors.New(rpcErr.Message)
	}
	return err
}

func (h *handler) toolListSkills(_ context.Context, _ *mcp.CallToolRequest, in ListSkillsInput) (*mcp.CallToolResult, ListSkillsOutput, error) {
	page, next, err := h.page(in.Cursor)
	if err != nil {
		return nil, ListSkillsOutput{}, toolError(err)
	}
	out := ListSkillsOutput{Skills: make([]ToolSkill, 0, len(page)), NextCursor: next}
	for _, s := range page {
		out.Skills = append(out.Skills, ToolSkill{Name: s.Name, Description: s.Description, URI: s.URI})
	}
	return nil, out, nil
}

func (h *handler) toolGetSkill(ctx context.Context, _ *mcp.CallToolRequest, in GetSkillInput) (*mcp.CallToolResult, GetSkillOutput, error) {
	notFound := fmt.Errorf("skill not found: %s", truncate(in.Name))
	if in.Name == "" || strings.ContainsAny(in.Name, "/?#") {
		return nil, GetSkillOutput{}, notFound
	}
	s, ok := h.catalog.GetByURI(skills.ResourceURI(in.Name, skills.SkillManifest))
	if !ok {
		return nil, GetSkillOutput{}, notFound
	}
	c, err := h.readFile(ctx, s.URI)
	if err != nil {
		if errors.Is(err, skills.ErrNotFound) {
			return nil, GetSkillOutput{}, notFound
		}
		return nil, GetSkillOutput{}, toolError(err)
	}
	out := GetSkillOutput{Name: s.Name, URI: s.URI, Content: c.Text, Resources: toWire(s).Resources}

	var b strings.Builder
	b.WriteString(c.Text)
	b.WriteString("\n\n---\nFiles of skill ")
	b.WriteString(s.Name)
	b.WriteString(" (read them with read_skill_file):\n")
	for _, r := range out.Resources {
		fmt.Fprintf(&b, "- %s (%d bytes, %s)\n", r.URI, r.Size, r.Digest)
	}
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}}
	return res, out, nil
}

func (h *handler) toolReadSkillFile(ctx context.Context, _ *mcp.CallToolRequest, in ReadSkillFileInput) (*mcp.CallToolResult, any, error) {
	c, err := h.readFile(ctx, in.URI)
	if err != nil {
		if errors.Is(err, skills.ErrNotFound) {
			return nil, nil, fmt.Errorf("file not found: %s", truncate(in.URI))
		}
		return nil, nil, toolError(err)
	}
	var content mcp.Content = &mcp.EmbeddedResource{Resource: c}
	if c.Blob == nil {
		content = &mcp.TextContent{Text: c.Text}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{content}}, nil, nil
}

// toolCall summarizes a tools/call request for telemetry.
type toolCall struct {
	tool      string
	skillName string
	uri       string
	isError   bool
}

func newToolCall(p *mcp.CallToolParamsRaw, res mcp.Result, err error) *toolCall {
	c := &toolCall{tool: ClampTool(p.Name), isError: err != nil}
	if r, ok := res.(*mcp.CallToolResult); ok && r != nil && r.IsError {
		c.isError = true
	}
	if c.tool == toolUnknown {
		return c
	}
	var args struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	if json.Unmarshal(p.Arguments, &args) == nil {
		c.skillName, c.uri = args.Name, args.URI
	}
	return c
}
