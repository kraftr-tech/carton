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

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kraftr-tech/carton/internal/mcpserver"
	"github.com/kraftr-tech/carton/internal/skills"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type env struct {
	mcpURL  string
	metrics *mcpserver.Metrics
	logs    *syncBuffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "hello", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("---\nname: hello\ndescription: Say hello.\n---\nHello!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cat, err := skills.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	m := mcpserver.NewMetrics()
	m.SetSkillsCounts(len(cat.List()), nil)
	srv, err := mcpserver.New(cat, mcpserver.Options{Metrics: m, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	hs := NewMCPServer(":0", srv, MCPConfig{}, m, logger)
	if hs.ReadHeaderTimeout == 0 || hs.WriteTimeout == 0 || hs.IdleTimeout == 0 || hs.ReadTimeout == 0 {
		t.Fatalf("timeouts not set: %+v", hs)
	}
	ts := httptest.NewServer(hs.Handler)
	t.Cleanup(ts.Close)
	return &env{mcpURL: ts.URL + MCPPath, metrics: m, logs: logs}
}

func rpc(t *testing.T, url string, id int, method string, params any, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decoding %q: %v", raw, err)
		}
	}
	return resp, out
}

func TestStatelessJSONFlow(t *testing.T) {
	e := newEnv(t)
	resp, out := rpc(t, e.mcpURL, 1, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "curl", "version": "0"},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	if resp.Header.Get("Mcp-Session-Id") != "" {
		t.Fatalf("stateless server must not issue a session id")
	}
	result := out["result"].(map[string]any)
	caps := result["capabilities"].(map[string]any)
	if _, ok := caps["extensions"].(map[string]any)[mcpserver.ExtensionName]; !ok {
		t.Fatalf("missing skills extension: %v", caps)
	}

	// Independent requests, no session id.
	hdr := map[string]string{"Mcp-Protocol-Version": "2025-11-25"}
	resp, out = rpc(t, e.mcpURL, 2, mcpserver.MethodSkillsList, map[string]any{}, hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("skills/list status = %d", resp.StatusCode)
	}
	skillsList := out["result"].(map[string]any)["skills"].([]any)
	if len(skillsList) != 1 {
		t.Fatalf("skills = %v", out)
	}
	resp, out = rpc(t, e.mcpURL, 3, "resources/read", map[string]any{"uri": "skill://hello/SKILL.md"}, hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resources/read status = %d", resp.StatusCode)
	}
	contents := out["result"].(map[string]any)["contents"].([]any)
	if !strings.Contains(contents[0].(map[string]any)["text"].(string), "Hello!") {
		t.Fatalf("contents = %v", contents)
	}
	if !strings.Contains(e.logs.String(), `"http_status":200`) || !strings.Contains(e.logs.String(), `"mcp_method":"skills/list"`) {
		t.Fatalf("missing access/protocol logs:\n%s", e.logs.String())
	}
}

func TestMethodNotAllowed(t *testing.T) {
	e := newEnv(t)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, e.mcpURL, nil)
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestOriginRejected(t *testing.T) {
	e := newEnv(t)
	resp, _ := rpc(t, e.mcpURL, 1, "ping", nil, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(e.logs.String(), `"http_status":403`) {
		t.Fatalf("403 not logged:\n%s", e.logs.String())
	}
}

func TestBodyTooLarge(t *testing.T) {
	e := newEnv(t)
	big := strings.Repeat("a", MaxRequestBodyBytes+1)
	resp, _ := rpc(t, e.mcpURL, 1, "ping", map[string]any{"pad": big}, nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

func TestMetricsNotOnMCPListener(t *testing.T) {
	e := newEnv(t)
	resp, err := http.Get(strings.TrimSuffix(e.mcpURL, MCPPath) + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestInFlightLimit(t *testing.T) {
	m := mcpserver.NewMetrics()
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		_, _ = w.Write([]byte("done"))
	})
	h := accessLog(m, logger, rejectOrigin(limitInFlight(1, logger, blocking)))

	done := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, MCPPath, nil))
		done <- rec.Code
	}()
	<-entered

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, MCPPath, nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("saturated: code=%d retry-after=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(logs.String(), "in-flight limit reached") || !strings.Contains(logs.String(), `"http_status":503`) {
		t.Fatalf("rejection not logged:\n%s", logs.String())
	}

	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request code = %d", code)
	}
	// Slot released: next request proceeds.
	go func() { <-entered }()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, MCPPath, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "done" {
		t.Fatalf("after release: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCountingWriterUnwrap(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec, status: http.StatusOK}
	if cw.Unwrap() != rec {
		t.Fatal("Unwrap")
	}
	if err := http.NewResponseController(cw).Flush(); err != nil {
		t.Fatalf("Flush via ResponseController: %v", err)
	}
}

func TestAdminServer(t *testing.T) {
	m := mcpserver.NewMetrics()
	m.SetSkillsCounts(2, nil)
	m.ObserveHTTPResponseBytes(100)
	a := NewAdminServer(":0", m)
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()

	get := func(path string) (int, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Fatalf("healthz = %d", code)
	}
	if code, _ := get("/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz before ready = %d", code)
	}
	a.SetReady(true)
	if code, _ := get("/readyz"); code != http.StatusOK {
		t.Fatalf("readyz after ready = %d", code)
	}
	a.SetReady(false)
	if code, _ := get("/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after unready = %d", code)
	}
	code, body := get("/metrics")
	if code != http.StatusOK {
		t.Fatalf("metrics = %d", code)
	}
	for _, want := range []string{
		"carton_skills_loaded 2",
		`carton_skills_quarantined{reason="name_collision"} 0`,
		`carton_skills_quarantined{reason="io_error"} 0`,
		"http_response_bytes_count 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
	if code, _ := get("/mcp"); code != http.StatusNotFound {
		t.Fatalf("/mcp on admin = %d", code)
	}
}

func TestAdminServerLifecycle(t *testing.T) {
	a := NewAdminServer("127.0.0.1:0", mcpserver.NewMetrics())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- a.Serve(ln) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Serve = %v", err)
	}
	// ListenAndServe on an invalid address fails immediately.
	if err := NewAdminServer("256.0.0.1:bad", mcpserver.NewMetrics()).ListenAndServe(); err == nil {
		t.Fatal("expected listen error")
	}
}
