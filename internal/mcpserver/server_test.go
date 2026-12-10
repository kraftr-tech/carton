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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kraftr-tech/carton/internal/skills"
)

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func skillMD(name string) string {
	return "---\nname: " + name + "\ndescription: The " + name + " skill.\nlicense: MIT\n---\n# " + name + "\n"
}

// newCatalog builds n skills (skill-000 .. skill-n) in a temp dir. The first
// skill also gets a binary asset and a large (> 256 KiB) file.
func newCatalog(t *testing.T, n int) *skills.Catalog {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		name := fmt.Sprintf("skill-%03d", i)
		writeFile(t, filepath.Join(dir, name, "SKILL.md"), skillMD(name))
		if i == 0 {
			writeFile(t, filepath.Join(dir, name, "assets", "logo.png"), "\x89PNG\x00\x01")
			writeFile(t, filepath.Join(dir, name, "big.txt"), strings.Repeat("x", LargeReadThresholdBytes+1))
		}
	}
	// A quarantined skill (missing SKILL.md) that must never be served.
	writeFile(t, filepath.Join(dir, "broken", "README.md"), "no manifest")
	cat, err := skills.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

type harness struct {
	cs      *mcp.ClientSession
	metrics *Metrics
	logs    *bytes.Buffer
}

func connect(t *testing.T, cat *skills.Catalog) *harness {
	t.Helper()
	return connectVersion(t, cat, "")
}

// connectVersion connects a client; protocolVersion "" uses the SDK default
// (2026-07-28 server/discover), older versions use the initialize handshake.
func connectVersion(t *testing.T, cat *skills.Catalog, protocolVersion string) *harness {
	t.Helper()
	return connectOpts(t, cat, protocolVersion, Options{})
}

// connectOpts connects a client to a server built with opts (Version, Metrics
// and Logger are set by the harness).
func connectOpts(t *testing.T, cat *skills.Catalog, protocolVersion string, opts Options) *harness {
	t.Helper()
	ctx := context.Background()
	logs := &bytes.Buffer{}
	m := NewMetrics()
	opts.Version = "test"
	opts.Metrics = m
	opts.Logger = slog.New(slog.NewJSONHandler(&syncWriter{w: logs}, nil))
	srv, err := New(cat, opts)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	if err := mcp.AddSendingCustomMethod[*SkillsListParams, *SkillsListResult](client, MethodSkillsList); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*SkillsGetParams, *SkillsGetResult](client, MethodSkillsGet); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &harness{cs: cs, metrics: m, logs: logs}
}

func (h *harness) list(t *testing.T, cursor string) (*SkillsListResult, error) {
	t.Helper()
	return mcp.CallCustomMethod[*SkillsListParams, *SkillsListResult](
		context.Background(), h.cs, MethodSkillsList, &SkillsListParams{Cursor: cursor})
}

func (h *harness) get(t *testing.T, uri string) (*SkillsGetResult, error) {
	t.Helper()
	return mcp.CallCustomMethod[*SkillsGetParams, *SkillsGetResult](
		context.Background(), h.cs, MethodSkillsGet, &SkillsGetParams{URI: uri})
}

func wantCode(t *testing.T, err error, code int64) {
	t.Helper()
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error %v (%T) is not a *jsonrpc.Error", err, err)
	}
	if rpcErr.Code != code {
		t.Fatalf("error code = %d (%s), want %d", rpcErr.Code, rpcErr.Message, code)
	}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met before deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHandshakeAdvertisesCapabilities(t *testing.T) {
	tests := []struct {
		version string
		methods []string // methods recorded with error code "none"
	}{
		{"2025-11-25", []string{"initialize", "notifications/initialized"}},
		{"2025-06-18", []string{"initialize", "notifications/initialized"}},
		{"", []string{"server/discover"}},
	}
	for _, tc := range tests {
		t.Run("version="+tc.version, func(t *testing.T) {
			h := connectVersion(t, newCatalog(t, 1), tc.version)
			init := h.cs.InitializeResult()
			if init.ServerInfo.Name != "carton-server" || init.ServerInfo.Version != "test" {
				t.Fatalf("serverInfo = %+v", init.ServerInfo)
			}
			if init.Capabilities.Resources == nil {
				t.Fatalf("resources capability not advertised")
			}
			if _, ok := init.Capabilities.Extensions[ExtensionName]; !ok {
				t.Fatalf("extension %s not advertised: %+v", ExtensionName, init.Capabilities.Extensions)
			}
			for _, m := range tc.methods {
				eventually(t, func() bool {
					return testutil.ToFloat64(h.metrics.requestsTotal.WithLabelValues(m, "none")) == 1
				})
			}
			if got := testutil.ToFloat64(h.metrics.requestsTotal.WithLabelValues("unknown", "none")); got != 0 {
				t.Fatalf("unexpected unknown methods: %v", got)
			}
			// Skills methods work on every protocol version.
			if res, err := h.list(t, ""); err != nil || len(res.Skills) != 1 {
				t.Fatalf("skills/list: %+v, %v", res, err)
			}
		})
	}
}

func TestResourcesListAndTemplates(t *testing.T) {
	h := connect(t, newCatalog(t, 1))
	ctx := context.Background()
	rl, err := h.cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// One entrypoint per healthy skill; the quarantined "broken" mount and
	// supporting files are not listed.
	if len(rl.Resources) != 1 {
		t.Fatalf("resources/list = %d entries, want 1", len(rl.Resources))
	}
	r := rl.Resources[0]
	if r.URI != "skill://skill-000/SKILL.md" || r.Name != "skill-000" || r.Description != "The skill-000 skill." ||
		r.MIMEType != "text/markdown" || r.Size == 0 {
		t.Fatalf("unexpected resource: %+v", r)
	}
	if rr, err := h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: r.URI}); err != nil ||
		!strings.Contains(rr.Contents[0].Text, "name: skill-000") {
		t.Fatalf("reading listed resource: %+v, %v", rr, err)
	}
	tl, err := h.cs.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.ResourceTemplates) != 1 || tl.ResourceTemplates[0].Name != ResourceTemplateName ||
		tl.ResourceTemplates[0].URITemplate != ResourceTemplateURI {
		t.Fatalf("unexpected templates: %+v", tl.ResourceTemplates)
	}
}

func TestSkillsListEmpty(t *testing.T) {
	cat, err := skills.LoadDir(filepath.Join(t.TempDir(), "none"))
	if err != nil {
		t.Fatal(err)
	}
	h := connect(t, cat)
	res, err := h.list(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Skills == nil || len(res.Skills) != 0 || res.NextCursor != "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.ResultType != ResultTypeComplete || res.TTLMs != DefaultTTLMs || res.CacheScope != CacheScopePublic {
		t.Fatalf("unexpected envelope: %+v", res)
	}
}

func TestSkillsListPagination(t *testing.T) {
	const total = 2*DefaultPageSize + 3
	h := connect(t, newCatalog(t, total))
	var names []string
	cursor := ""
	pages := 0
	for {
		res, err := h.list(t, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if len(res.Skills) > DefaultPageSize {
			t.Fatalf("page has %d skills", len(res.Skills))
		}
		for _, s := range res.Skills {
			names = append(names, s.Frontmatter["name"].(string))
			if s.URI != "skill://"+s.Frontmatter["name"].(string)+"/SKILL.md" {
				t.Fatalf("bad skill uri %q", s.URI)
			}
			if s.Frontmatter["license"] != "MIT" {
				t.Fatalf("extra frontmatter not preserved: %+v", s.Frontmatter)
			}
			if len(s.Resources) == 0 {
				t.Fatalf("skill %s has no resources", s.URI)
			}
			for _, r := range s.Resources {
				if !digestRE.MatchString(r.Digest) || r.Size <= 0 {
					t.Fatalf("bad resource %+v", r)
				}
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if pages != 3 || len(names) != total {
		t.Fatalf("pages=%d names=%d", pages, len(names))
	}
	for i, n := range names {
		if n != fmt.Sprintf("skill-%03d", i) {
			t.Fatalf("names[%d] = %s, want sorted order", i, n)
		}
	}
	// Single page when everything fits.
	h1 := connect(t, newCatalog(t, 2))
	res, err := h1.list(t, "")
	if err != nil || len(res.Skills) != 2 || res.NextCursor != "" {
		t.Fatalf("single page: %+v, %v", res, err)
	}
}

func TestSkillsListCursorErrors(t *testing.T) {
	h := connect(t, newCatalog(t, 3))
	for _, c := range []string{"!!!", EncodeCursor(-1), "YWJj" /* "abc" */} {
		_, err := h.list(t, c)
		wantCode(t, err, jsonrpc.CodeInvalidParams)
	}
	res, err := h.list(t, EncodeCursor(1000))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skills) != 0 || res.NextCursor != "" || res.Skills == nil {
		t.Fatalf("out-of-range cursor: %+v", res)
	}
	if got := testutil.ToFloat64(h.metrics.requestsTotal.WithLabelValues(MethodSkillsList, "-32602")); got != 3 {
		t.Fatalf("skills/list -32602 count = %v", got)
	}
}

func TestSkillsGet(t *testing.T) {
	h := connect(t, newCatalog(t, 2))
	res, err := h.get(t, "skill://skill-000/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if res.Skill.URI != "skill://skill-000/SKILL.md" || res.ResultType != ResultTypeComplete ||
		res.TTLMs != DefaultTTLMs || res.CacheScope != CacheScopePublic {
		t.Fatalf("unexpected result %+v", res)
	}
	var uris []string
	for _, r := range res.Skill.Resources {
		uris = append(uris, r.URI)
	}
	want := "skill://skill-000/SKILL.md,skill://skill-000/assets/logo.png,skill://skill-000/big.txt"
	if strings.Join(uris, ",") != want {
		t.Fatalf("resources = %v", uris)
	}
	for _, uri := range []string{"", "skill://nope/SKILL.md", "skill://broken/SKILL.md", "skill://skill-000/big.txt"} {
		_, err := h.get(t, uri)
		wantCode(t, err, jsonrpc.CodeInvalidParams)
	}
	if !strings.Contains(h.logs.String(), `"skill_name":"nope"`) {
		t.Fatalf("expected skill_name in logs:\n%s", h.logs.String())
	}
}

func TestResourcesRead(t *testing.T) {
	h := connect(t, newCatalog(t, 1))
	ctx := context.Background()

	res, err := h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://skill-000/SKILL.md"})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Contents[0]
	if c.Text != skillMD("skill-000") || c.MIMEType != "text/markdown" || c.Blob != nil {
		t.Fatalf("SKILL.md contents = %+v", c)
	}

	res, err = h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://skill-000/assets/logo.png"})
	if err != nil {
		t.Fatal(err)
	}
	c = res.Contents[0]
	if !bytes.Equal(c.Blob, []byte("\x89PNG\x00\x01")) || c.Text != "" || c.MIMEType != "image/png" {
		t.Fatalf("binary contents = %+v", c)
	}

	res, err = h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://skill-000/big.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Contents[0].Text) != LargeReadThresholdBytes+1 {
		t.Fatalf("large read returned %d bytes", len(res.Contents[0].Text))
	}

	for _, uri := range []string{
		"skill://skill-000/../../etc/passwd",
		"skill://skill-000/missing.md",
		"skill://broken/README.md",
		"file:///etc/passwd",
	} {
		_, err := h.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		wantCode(t, err, jsonrpc.CodeInvalidParams)
	}
}

func TestLargeReadSemaphore(t *testing.T) {
	cat := newCatalog(t, 1)
	opts := Options{MaxConcurrentLargeReads: 1, ReadSemaphoreTimeout: 50 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)}
	opts.setDefaults()
	h := &handler{catalog: cat, opts: opts, largeReads: make(chan struct{}, 1)}
	h.largeReads <- struct{}{} // saturate

	read := func(ctx context.Context, uri string) error {
		_, err := h.readResource(ctx, &mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: uri}})
		return err
	}
	start := time.Now()
	wantCode(t, read(context.Background(), "skill://skill-000/big.txt"), CodeServerBusy)
	if time.Since(start) < 50*time.Millisecond {
		t.Fatalf("large read returned before timeout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wantCode(t, read(ctx, "skill://skill-000/big.txt"), CodeServerBusy)

	// Small reads bypass the saturated semaphore immediately.
	start = time.Now()
	if err := read(context.Background(), "skill://skill-000/SKILL.md"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 40*time.Millisecond {
		t.Fatalf("small read was blocked")
	}

	// Releasing the slot lets a large read through and releases it afterwards.
	<-h.largeReads
	if err := read(context.Background(), "skill://skill-000/big.txt"); err != nil {
		t.Fatal(err)
	}
	if len(h.largeReads) != 0 {
		t.Fatalf("slot not released")
	}

	// Catalog closed underneath: read errors are surfaced.
	_ = cat.Close()
	wantCode(t, read(context.Background(), "skill://skill-000/SKILL.md"), jsonrpc.CodeInvalidParams)
}

func TestTelemetryClampsUnknownMethods(t *testing.T) {
	m := NewMetrics()
	logs := &bytes.Buffer{}
	h := &handler{opts: Options{Metrics: m, Logger: slog.New(slog.NewJSONHandler(logs, nil))}}
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return nil, errors.New("boom")
	}
	req := &mcp.ServerRequest[*SkillsGetParams]{Params: &SkillsGetParams{URI: "skill://x/SKILL.md"}}
	if _, err := h.telemetry(next)(context.Background(), "acme/whatever", req); err == nil {
		t.Fatal("expected error")
	}
	if got := testutil.ToFloat64(m.requestsTotal.WithLabelValues("unknown", "-32603")); got != 1 {
		t.Fatalf("unknown/-32603 = %v", got)
	}
	if !strings.Contains(logs.String(), `"mcp_method":"unknown"`) || !strings.Contains(logs.String(), `"skill_name":"x"`) {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestHelpers(t *testing.T) {
	if ClampMethod("skills/list") != "skills/list" || ClampMethod("evil/method") != "unknown" {
		t.Fatal("ClampMethod")
	}
	if ErrorCode(nil) != "none" || ErrorCode(io.EOF) != "-32603" ||
		ErrorCode(fmt.Errorf("wrap: %w", &jsonrpc.Error{Code: -32602})) != "-32602" {
		t.Fatal("ErrorCode")
	}
	if skillNameFromURI("skill://a/b/c") != "a" || skillNameFromURI("file:///x") != "" {
		t.Fatal("skillNameFromURI")
	}
	if len(truncate(strings.Repeat("a", 1000))) != maxLogFieldLen {
		t.Fatal("truncate")
	}
	if _, err := New(nil, Options{}); err == nil {
		t.Fatal("New(nil) should fail")
	}
	o := Options{PageSize: 1000}
	o.setDefaults()
	if o.PageSize != DefaultPageSize || o.Version != "dev" || o.MaxConcurrentLargeReads != 2 ||
		o.ReadSemaphoreTimeout != 5*time.Second || o.Metrics == nil || o.Logger == nil {
		t.Fatalf("defaults = %+v", o)
	}
	if w := toWire(skills.SkillEntry{}); w.Frontmatter == nil || w.Resources == nil {
		t.Fatal("toWire must produce non-nil maps/slices")
	}
}

func TestMetricsSkillsCounts(t *testing.T) {
	m := NewMetrics()
	for _, r := range skills.AllQuarantineReasons {
		if got := testutil.ToFloat64(m.skillsQuarantined.WithLabelValues(string(r))); got != 0 {
			t.Fatalf("%s = %v", r, got)
		}
	}
	m.SetSkillsCounts(3, map[skills.QuarantineReason]int{skills.ReasonNameCollision: 2})
	if testutil.ToFloat64(m.skillsLoaded) != 3 ||
		testutil.ToFloat64(m.skillsQuarantined.WithLabelValues("name_collision")) != 2 ||
		testutil.ToFloat64(m.skillsQuarantined.WithLabelValues("io_error")) != 0 {
		t.Fatal("SetSkillsCounts")
	}
	m.ObserveHTTPResponseBytes(2048)
	if testutil.CollectAndCount(m.httpResponseBytes) != 1 {
		t.Fatal("http_response_bytes not collected")
	}
}

// syncWriter serializes writes from server goroutines.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}
