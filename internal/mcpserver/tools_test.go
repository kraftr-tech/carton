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
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kraftr-tech/carton/internal/skills"
)

func (h *harness) call(t *testing.T, tool string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

func text(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("content = %d blocks, want 1", len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want *mcp.TextContent", res.Content[0])
	}
	return tc.Text
}

func wantToolError(t *testing.T, res *mcp.CallToolResult, msg string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("IsError = false, want a tool error containing %q", msg)
	}
	if got := text(t, res); !strings.Contains(got, msg) {
		t.Fatalf("error text = %q, want %q", got, msg)
	}
}

func structured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	var out T
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestToolsAdvertised(t *testing.T) {
	for _, version := range []string{"2025-11-25", ""} {
		t.Run("version="+version, func(t *testing.T) {
			h := connectVersion(t, newCatalog(t, 1), version)
			init := h.cs.InitializeResult()
			if init.Capabilities.Tools == nil {
				t.Fatal("tools capability not advertised")
			}
			if init.Instructions != ServerInstructions {
				t.Fatalf("instructions = %q", init.Instructions)
			}
			tl, err := h.cs.ListTools(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tl.Tools {
				names = append(names, tool.Name)
				a := tool.Annotations
				if a == nil || !a.ReadOnlyHint || !a.IdempotentHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
					t.Fatalf("%s annotations = %+v", tool.Name, a)
				}
			}
			if strings.Join(names, ",") != "get_skill,list_skills,read_skill_file" {
				t.Fatalf("tools = %v", names)
			}
			eventually(t, func() bool {
				return testutil.ToFloat64(h.metrics.requestsTotal.WithLabelValues("tools/list", "none")) == 1
			})
		})
	}
}

func TestToolsDisabled(t *testing.T) {
	h := connectOpts(t, newCatalog(t, 1), "2025-11-25", Options{DisableCompatTools: true})
	init := h.cs.InitializeResult()
	if init.Capabilities.Tools != nil || init.Instructions != "" {
		t.Fatalf("tools or instructions advertised: %+v, %q", init.Capabilities.Tools, init.Instructions)
	}
	// SEP-2640 keeps working.
	if res, err := h.list(t, ""); err != nil || len(res.Skills) != 1 {
		t.Fatalf("skills/list: %+v, %v", res, err)
	}
}

func TestListSkillsTool(t *testing.T) {
	h := connect(t, newCatalog(t, 30))
	first := h.call(t, ToolListSkills, map[string]any{})
	if first.IsError {
		t.Fatalf("list_skills: %s", text(t, first))
	}
	page1 := structured[ListSkillsOutput](t, first)
	if len(page1.Skills) != DefaultPageSize || page1.NextCursor != EncodeCursor(DefaultPageSize) {
		t.Fatalf("page 1 = %d skills, next %q", len(page1.Skills), page1.NextCursor)
	}
	s0 := page1.Skills[0]
	if s0.Name != "skill-000" || s0.Description != "The skill-000 skill." || s0.URI != "skill://skill-000/SKILL.md" {
		t.Fatalf("first skill = %+v", s0)
	}
	// The text block mirrors the structured result for clients that ignore it.
	if !strings.Contains(text(t, first), `"name":"skill-000"`) {
		t.Fatalf("text = %s", text(t, first))
	}
	page2 := structured[ListSkillsOutput](t, h.call(t, ToolListSkills, map[string]any{"cursor": page1.NextCursor}))
	if len(page2.Skills) != 5 || page2.NextCursor != "" || page2.Skills[4].Name != "skill-029" {
		t.Fatalf("page 2 = %+v", page2)
	}
	// Same pages as skills/list.
	sep, err := h.list(t, page1.NextCursor)
	if err != nil || len(sep.Skills) != len(page2.Skills) || sep.Skills[0].URI != page2.Skills[0].URI {
		t.Fatalf("skills/list page 2 = %+v, %v", sep, err)
	}
	wantToolError(t, h.call(t, ToolListSkills, map[string]any{"cursor": "!!"}), "invalid cursor")
}

func TestListSkillsToolEmpty(t *testing.T) {
	cat, err := skills.LoadDir(filepath.Join(t.TempDir(), "none"))
	if err != nil {
		t.Fatal(err)
	}
	h := connect(t, cat)
	res := h.call(t, ToolListSkills, nil)
	if out := structured[ListSkillsOutput](t, res); res.IsError || out.Skills == nil || len(out.Skills) != 0 {
		t.Fatalf("empty catalog: %+v (raw %v)", out, res.StructuredContent)
	}
	if !strings.Contains(text(t, res), `"skills":[]`) {
		t.Fatalf("text = %s", text(t, res))
	}
}

func TestGetSkillTool(t *testing.T) {
	h := connect(t, newCatalog(t, 1))
	res := h.call(t, ToolGetSkill, map[string]any{"name": "skill-000"})
	if res.IsError {
		t.Fatalf("get_skill: %s", text(t, res))
	}
	out := structured[GetSkillOutput](t, res)
	if out.Name != "skill-000" || out.URI != "skill://skill-000/SKILL.md" || out.Content != skillMD("skill-000") {
		t.Fatalf("output = %+v", out)
	}
	if len(out.Resources) != 3 {
		t.Fatalf("resources = %+v", out.Resources)
	}
	for _, r := range out.Resources {
		if !digestRE.MatchString(r.Digest) || r.Size == 0 {
			t.Fatalf("resource = %+v", r)
		}
	}
	body := text(t, res)
	if !strings.HasPrefix(body, skillMD("skill-000")) || !strings.Contains(body, "skill://skill-000/assets/logo.png") {
		t.Fatalf("text = %s", body)
	}

	for _, name := range []string{"nope", "broken", "", "skill-000/SKILL.md", "../skill-000"} {
		wantToolError(t, h.call(t, ToolGetSkill, map[string]any{"name": name}), "skill not found")
	}
	// Schema validation failures are tool errors too.
	if res := h.call(t, ToolGetSkill, map[string]any{}); !res.IsError {
		t.Fatal("missing name accepted")
	}
}

func TestReadSkillFileTool(t *testing.T) {
	h := connect(t, newCatalog(t, 1))
	if got := text(t, h.call(t, ToolReadSkillFile, map[string]any{"uri": "skill://skill-000/SKILL.md"})); got != skillMD("skill-000") {
		t.Fatalf("SKILL.md = %q", got)
	}
	res := h.call(t, ToolReadSkillFile, map[string]any{"uri": "skill://skill-000/assets/logo.png"})
	er, ok := res.Content[0].(*mcp.EmbeddedResource)
	if res.IsError || !ok || string(er.Resource.Blob) != "\x89PNG\x00\x01" || er.Resource.URI != "skill://skill-000/assets/logo.png" {
		t.Fatalf("binary read = %+v", res.Content[0])
	}
	if got := text(t, h.call(t, ToolReadSkillFile, map[string]any{"uri": "skill://skill-000/big.txt"})); len(got) != LargeReadThresholdBytes+1 {
		t.Fatalf("large read = %d bytes", len(got))
	}
	for _, uri := range []string{"skill://skill-000/missing.md", "skill://foo/../../etc/passwd", "skill://broken/README.md", "/etc/passwd"} {
		wantToolError(t, h.call(t, ToolReadSkillFile, map[string]any{"uri": uri}), "file not found")
	}
}

func TestReadSkillFileToolBusy(t *testing.T) {
	cat := newCatalog(t, 1)
	opts := Options{MaxConcurrentLargeReads: 1, ReadSemaphoreTimeout: 20 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)}
	opts.setDefaults()
	h := &handler{catalog: cat, opts: opts, largeReads: make(chan struct{}, 1)}
	h.largeReads <- struct{}{} // saturate

	_, _, err := h.toolReadSkillFile(context.Background(), nil, ReadSkillFileInput{URI: "skill://skill-000/big.txt"})
	if err == nil || err.Error() != "server busy, retry" {
		t.Fatalf("busy read err = %v", err)
	}
	// Small reads are not blocked.
	if _, _, err := h.toolReadSkillFile(context.Background(), nil, ReadSkillFileInput{URI: "skill://skill-000/SKILL.md"}); err != nil {
		t.Fatal(err)
	}
	// get_skill surfaces catalog read failures as tool errors.
	_ = cat.Close()
	if _, _, err := h.toolGetSkill(context.Background(), nil, GetSkillInput{Name: "skill-000"}); err == nil ||
		!strings.Contains(err.Error(), "skill not found") {
		t.Fatalf("closed catalog err = %v", err)
	}
}

func TestToolError(t *testing.T) {
	if got := toolError(invalidParams("invalid cursor")).Error(); got != "invalid cursor" {
		t.Fatalf("invalid params -> %q", got)
	}
	plain := errors.New("boom")
	if toolError(plain) != plain {
		t.Fatal("plain errors must pass through")
	}
	if ClampTool(ToolGetSkill) != ToolGetSkill || ClampTool("rm_rf") != "unknown" {
		t.Fatal("ClampTool")
	}
}

func TestToolTelemetry(t *testing.T) {
	h := connect(t, newCatalog(t, 1))
	h.call(t, ToolGetSkill, map[string]any{"name": "skill-000"})
	h.call(t, ToolReadSkillFile, map[string]any{"uri": "skill://skill-000/nope"})
	if _, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "rm_rf"}); err == nil {
		t.Fatal("unknown tool accepted")
	}
	eventually(t, func() bool {
		return testutil.ToFloat64(h.metrics.toolCalls.WithLabelValues(ToolGetSkill, "false")) == 1 &&
			testutil.ToFloat64(h.metrics.toolCalls.WithLabelValues(ToolReadSkillFile, "true")) == 1 &&
			testutil.ToFloat64(h.metrics.toolCalls.WithLabelValues("unknown", "true")) == 1
	})
	// Tool errors are successful JSON-RPC calls.
	if got := testutil.ToFloat64(h.metrics.requestsTotal.WithLabelValues("tools/call", "none")); got != 2 {
		t.Fatalf("tools/call none = %v", got)
	}
	logs := h.logs.String()
	for _, want := range []string{
		`"mcp_method":"tools/call"`, `"tool_name":"get_skill"`, `"tool_is_error":false`, `"skill_name":"skill-000"`,
		`"tool_name":"read_skill_file"`, `"tool_is_error":true`, `"skill_uri":"skill://skill-000/nope"`,
		`"tool_name":"unknown"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs missing %s:\n%s", want, logs)
		}
	}
}
