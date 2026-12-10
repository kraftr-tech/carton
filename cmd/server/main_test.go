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

package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kraftr-tech/carton/internal/validation"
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

func TestParseFlagsErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--max-in-flight=0"},
		{"--max-concurrent-large-reads=-1"},
		{"--log-level=verbose"},
		{"--unknown"},
		{"extra-arg"},
		{"-h"},
	} {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, io.Discard, &stderr); code != exitUsage {
			t.Errorf("run(%v) = %d, want %d", args, code, exitUsage)
		}
	}
	cfg, err := parseFlags([]string{"--log-level=DEBUG"}, io.Discard)
	if err != nil || cfg.logLevel.String() != "DEBUG" || cfg.skillsDir != "/skills" ||
		cfg.mcpAddr != ":8080" || cfg.adminAddr != ":9090" || cfg.maxInFlight != 16 || cfg.maxConcurrentLargeReads != 2 || !cfg.compatTools {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
}

type started struct {
	mcp, admin string
	logs       *syncBuffer
	cancel     context.CancelFunc
	done       chan int
}

func start(t *testing.T, skillsDir string, extra ...string) *started {
	t.Helper()
	addrs := make(chan [2]string, 1)
	onListening = func(m, a net.Addr) { addrs <- [2]string{m.String(), a.String()} }
	t.Cleanup(func() { onListening = func(_, _ net.Addr) {} })
	ctx, cancel := context.WithCancel(context.Background())
	s := &started{logs: &syncBuffer{}, cancel: cancel, done: make(chan int, 1)}
	args := append([]string{"--skills-dir=" + skillsDir, "--mcp-addr=127.0.0.1:0", "--admin-addr=127.0.0.1:0"}, extra...)
	go func() { s.done <- run(ctx, args, s.logs, io.Discard) }()
	select {
	case a := <-addrs:
		s.mcp, s.admin = a[0], a[1]
	case code := <-s.done:
		t.Fatalf("run exited early with %d:\n%s", code, s.logs.String())
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}
	return s
}

func (s *started) stop(t *testing.T) int {
	t.Helper()
	s.cancel()
	select {
	case code := <-s.done:
		return code
	case <-time.After(20 * time.Second):
		t.Fatal("server did not stop")
		return -1
	}
}

func status(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func writeSkill(t *testing.T, dir, mount, name string) {
	t.Helper()
	p := filepath.Join(dir, mount, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: " + name + "\ndescription: d\n---\nbody\n"
	if err := os.WriteFile(p, []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunHealthy(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "hello", "hello")
	s := start(t, dir, "--log-level=debug")
	if code := status(t, "http://"+s.admin+"/readyz"); code != http.StatusOK {
		t.Fatalf("readyz = %d", code)
	}
	if code, b := postMCP(t, s.mcp, `{"jsonrpc":"2.0","id":1,"method":"skills/list","params":{}}`); code != http.StatusOK ||
		!strings.Contains(b, "skill://hello/SKILL.md") {
		t.Fatalf("skills/list: %d %s", code, b)
	}
	// Compatibility tools work over stateless HTTP without a session.
	if code, b := postMCP(t, s.mcp, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`); code != http.StatusOK ||
		!strings.Contains(b, `"name":"get_skill"`) {
		t.Fatalf("tools/list: %d %s", code, b)
	}
	if code, b := postMCP(t, s.mcp, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_skill","arguments":{"name":"hello"}}}`); code != http.StatusOK ||
		!strings.Contains(b, `body`) || strings.Contains(b, `"isError":true`) {
		t.Fatalf("tools/call: %d %s", code, b)
	}
	if code := s.stop(t); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	logs := s.logs.String()
	for _, want := range []string{`"msg":"skill loaded"`, `"mount_name":"hello"`, `"msg":"stopped"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs missing %s:\n%s", want, logs)
		}
	}
}

func postMCP(t *testing.T, addr, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b)
}

func TestRunCompatToolsDisabled(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "hello", "hello")
	s := start(t, dir, "--compat-tools=false")
	if code, b := postMCP(t, s.mcp, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`); code != http.StatusOK ||
		strings.Contains(b, "get_skill") {
		t.Fatalf("tools/list: %d %s", code, b)
	}
	if code := s.stop(t); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
}

func TestRunQuarantineWithholdsReadiness(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "a", "dup")
	writeSkill(t, dir, "b", "dup")
	s := start(t, dir)
	if code := status(t, "http://"+s.admin+"/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz = %d, want 503", code)
	}
	if code := status(t, "http://"+s.admin+"/healthz"); code != http.StatusOK {
		t.Fatalf("healthz = %d", code)
	}
	if code := s.stop(t); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(s.logs.String(), `"reason":"name_collision"`) {
		t.Fatalf("quarantine not logged:\n%s", s.logs.String())
	}
}

func readReport(t *testing.T, path string) validation.Report {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := validation.Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestValidateReportsQuarantine(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "a", "dup")
	writeSkill(t, dir, "b", "dup")
	writeSkill(t, dir, "ok", "ok")
	report := filepath.Join(t.TempDir(), "report")
	var logs syncBuffer
	code := run(context.Background(), []string{"validate", "--skills-dir=" + dir, "--report-file=" + report}, &logs, io.Discard)
	if code != exitOK {
		t.Fatalf("exit = %d, want %d (quarantine is a successful validation)", code, exitOK)
	}
	r := readReport(t, report)
	if r.Loaded != 1 || r.QuarantinedCount != 2 || len(r.Quarantined) != 2 {
		t.Fatalf("report = %+v", r)
	}
	if len(r.Skills) != 1 || r.Skills[0].MountName != "ok" || r.Skills[0].Name != "ok" {
		t.Fatalf("loaded skills = %+v", r.Skills)
	}
	for i, mount := range []string{"a", "b"} {
		q := r.Quarantined[i]
		if q.MountName != mount || q.Reason != "name_collision" || !strings.Contains(q.Detail, `"dup"`) {
			t.Fatalf("entry %d = %+v", i, q)
		}
	}
	if !strings.Contains(logs.String(), `"msg":"skill quarantined"`) {
		t.Fatalf("quarantine not logged:\n%s", logs.String())
	}
}

func TestValidateHealthyAndEmpty(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "hello", "hello")
	for name, skillsDir := range map[string]string{"healthy": dir, "missing dir": filepath.Join(dir, "missing")} {
		t.Run(name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "report")
			if code := run(context.Background(), []string{"validate", "--skills-dir=" + skillsDir, "--report-file=" + report}, io.Discard, io.Discard); code != exitOK {
				t.Fatalf("exit = %d", code)
			}
			if r := readReport(t, report); r.QuarantinedCount != 0 || r.Error != "" {
				t.Fatalf("report = %+v", r)
			}
		})
	}
}

func TestValidateFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "report")
	if code := run(context.Background(), []string{"validate", "--skills-dir=" + file, "--report-file=" + report}, io.Discard, io.Discard); code != exitError {
		t.Fatalf("unindexable dir: exit = %d, want %d", code, exitError)
	}
	if r := readReport(t, report); r.Error == "" {
		t.Fatalf("report = %+v, want error", r)
	}
	unwritable := filepath.Join(t.TempDir(), "missing", "report")
	if code := run(context.Background(), []string{"validate", "--skills-dir=" + t.TempDir(), "--report-file=" + unwritable}, io.Discard, io.Discard); code != exitError {
		t.Fatalf("unwritable report: exit = %d, want %d", code, exitError)
	}
	for _, args := range [][]string{{"validate", "--bogus"}, {"validate", "extra"}} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != exitUsage {
			t.Fatalf("%v: exit = %d, want %d", args, code, exitUsage)
		}
	}
}

func TestRunEmptyCatalogIsReady(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "missing"))
	if code := status(t, "http://"+s.admin+"/readyz"); code != http.StatusOK {
		t.Fatalf("readyz = %d", code)
	}
	if code := s.stop(t); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
}

func TestRunFailures(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, args := range map[string][]string{
		"admin bind":     {"--admin-addr=" + busy.Addr().String(), "--mcp-addr=127.0.0.1:0", "--skills-dir=" + dir},
		"mcp bind":       {"--mcp-addr=" + busy.Addr().String(), "--admin-addr=127.0.0.1:0", "--skills-dir=" + dir},
		"skills is file": {"--skills-dir=" + file, "--mcp-addr=127.0.0.1:0", "--admin-addr=127.0.0.1:0"},
	} {
		t.Run(name, func(t *testing.T) {
			if code := run(context.Background(), args, io.Discard, io.Discard); code != exitError {
				t.Fatalf("exit = %d, want %d", code, exitError)
			}
		})
	}
}

func TestServeErr(t *testing.T) {
	if serveErr("x", nil) != nil || serveErr("x", http.ErrServerClosed) != nil {
		t.Fatal("graceful errors must be nil")
	}
	if err := serveErr("x", io.EOF); err == nil || !strings.Contains(err.Error(), "x listener") {
		t.Fatalf("serveErr = %v", err)
	}
}
