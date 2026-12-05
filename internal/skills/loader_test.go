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

package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func manifest(name, desc string, extra ...string) string {
	return "---\nname: " + name + "\ndescription: " + desc + "\n" + strings.Join(extra, "\n") +
		"\n---\n# " + name + "\n\nBody.\n"
}

// writeSkill creates root/mount with the given files (relative path -> content).
func writeSkill(t *testing.T, root, mount string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, mount, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, mount), 0o755); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, root string) *Catalog {
	t.Helper()
	cat, err := LoadDir(root)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	t.Cleanup(func() {
		if err := cat.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return cat
}

// expectQuarantine loads root and asserts exactly one quarantined skill.
func expectQuarantine(t *testing.T, root string, reason QuarantineReason, sub string) QuarantinedSkill {
	t.Helper()
	cat := load(t, root)
	q := cat.Quarantined()
	if len(q) != 1 {
		t.Fatalf("quarantined = %+v, want exactly 1", q)
	}
	if q[0].Reason != reason || q[0].SubReason != sub {
		t.Fatalf("quarantine = %s/%s (%s), want %s/%s", q[0].Reason, q[0].SubReason, q[0].Detail, reason, sub)
	}
	if len(cat.List()) != 0 {
		t.Fatalf("expected no loaded skills, got %d", len(cat.List()))
	}
	return q[0]
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func TestLoadDirValidBundle(t *testing.T) {
	root := t.TempDir()
	md := manifest("pdf-tools", "Work with PDFs.", "license: Apache-2.0", "metadata:\n  team: platform\n  tags: [a, b]")
	bin := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}
	writeSkill(t, root, "pdf", map[string]string{
		"SKILL.md":             md,
		"scripts/extract.py":   "print('héllo')\n",
		"ref/config.yaml":      "a: 1\n",
		"ref/data.json":        "{\"a\":1}\n",
		"ref/notes.txt":        "plain\n",
		"ref/query.sql":        "select 1;\n",
		"ref/x.toml":           "a = 1\n",
		"ref/x.xml":            "<a/>\n",
		"ref/x.csv":            "a,b\n",
		"ref/run.sh":           "#!/bin/sh\n",
		"ref/UPPER.MD":         "# upper\n",
		"assets/logo.png":      string(bin),
		"assets/bad.yaml":      "a: \x00\n",
		"assets/bad.json":      "{\x00}",
		"assets/bad.txt":       "nul\x00byte",
		"assets/noext":         "just text\n",
		"assets/with space.md": "# spaced\n",
	})
	cat := load(t, root)
	if q := cat.Quarantined(); len(q) != 0 {
		t.Fatalf("unexpected quarantine: %+v", q)
	}
	list := cat.List()
	if len(list) != 1 {
		t.Fatalf("len(List) = %d, want 1", len(list))
	}
	s := list[0]
	if s.Name != "pdf-tools" || s.MountName != "pdf" || s.Description != "Work with PDFs." {
		t.Fatalf("unexpected skill: %+v", s)
	}
	if s.URI != "skill://pdf-tools/SKILL.md" {
		t.Fatalf("URI = %q", s.URI)
	}
	if s.Frontmatter["license"] != "Apache-2.0" {
		t.Fatalf("custom frontmatter not preserved: %+v", s.Frontmatter)
	}
	if meta, ok := s.Frontmatter["metadata"].(map[string]any); !ok || meta["team"] != "platform" {
		t.Fatalf("nested frontmatter not preserved: %+v", s.Frontmatter)
	}
	if got, ok := cat.GetByURI(s.URI); !ok || got.Name != s.Name {
		t.Fatalf("GetByURI failed")
	}
	if _, ok := cat.GetByURI("skill://nope/SKILL.md"); ok {
		t.Fatalf("GetByURI should miss unknown URI")
	}

	wantMIME := map[string]struct {
		mime   string
		isText bool
	}{
		"SKILL.md":             {"text/markdown", true},
		"scripts/extract.py":   {"text/x-python", true},
		"ref/config.yaml":      {"application/yaml", true},
		"ref/data.json":        {"application/json", true},
		"ref/notes.txt":        {"text/plain", true},
		"ref/query.sql":        {"application/sql", true},
		"ref/x.toml":           {"application/toml", true},
		"ref/x.xml":            {"application/xml", true},
		"ref/x.csv":            {"text/csv", true},
		"ref/run.sh":           {"text/x-shellscript", true},
		"ref/UPPER.MD":         {"text/markdown", true},
		"assets/logo.png":      {"image/png", false},
		"assets/bad.yaml":      {mimeOctetStream, false},
		"assets/bad.json":      {mimeOctetStream, false},
		"assets/bad.txt":       {mimeOctetStream, false},
		"assets/noext":         {"text/plain", true},
		"assets/with space.md": {"text/markdown", true},
	}
	if len(s.Resources) != len(wantMIME) {
		t.Fatalf("len(Resources) = %d, want %d", len(s.Resources), len(wantMIME))
	}
	for i, r := range s.Resources {
		if i > 0 && s.Resources[i-1].URI >= r.URI {
			t.Fatalf("resources not sorted by URI: %q >= %q", s.Resources[i-1].URI, r.URI)
		}
		w, ok := wantMIME[r.RelPath]
		if !ok {
			t.Fatalf("unexpected resource %q", r.RelPath)
		}
		if r.MIMEType != w.mime || r.IsText != w.isText {
			t.Errorf("%s: mime=%q isText=%v, want %q %v", r.RelPath, r.MIMEType, r.IsText, w.mime, w.isText)
		}
		data, err := cat.ReadResource(r.URI)
		if err != nil {
			t.Fatalf("ReadResource(%s): %v", r.URI, err)
		}
		if int64(len(data)) != r.Size || sha(data) != r.SHA256 {
			t.Errorf("%s: size/digest mismatch", r.RelPath)
		}
		got, ok := cat.ResourceByURI(r.URI)
		if !ok || got != r {
			t.Errorf("ResourceByURI(%s) mismatch", r.URI)
		}
	}
	if _, ok := cat.ResourceByURI("skill://pdf-tools/assets/with%20space.md"); !ok {
		t.Errorf("expected percent-encoded URI for path with space")
	}
	data, err := cat.ReadResource("skill://pdf-tools/SKILL.md")
	if err != nil || string(data) != md {
		t.Fatalf("SKILL.md content mismatch: %v", err)
	}
	if _, err := cat.ReadResource("skill://pdf-tools/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadResource unknown = %v, want ErrNotFound", err)
	}
	if _, err := cat.ReadResource("skill://pdf-tools/../../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadResource traversal = %v, want ErrNotFound", err)
	}
}

func TestLoadDirEmptyAndMissing(t *testing.T) {
	for name, dir := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "does-not-exist"),
		"empty":   t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			cat := load(t, dir)
			if len(cat.List()) != 0 || len(cat.Quarantined()) != 0 {
				t.Fatalf("expected empty catalog")
			}
			if cat.List() == nil || cat.Quarantined() == nil {
				t.Fatalf("expected non-nil empty slices")
			}
		})
	}
}

func TestLoadDirRootIsFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDir(f); err == nil {
		t.Fatalf("expected error when skills dir is a file")
	}
}

func TestLoadDirIgnoresFilesAndQuarantinesTopLevelSymlink(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	writeSkill(t, other, "real", map[string]string{"SKILL.md": manifest("linked", "d")})
	writeSkill(t, root, "ok", map[string]string{"SKILL.md": manifest("ok", "d")})
	if err := os.WriteFile(filepath.Join(root, ".DS_Store"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "real"), filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	cat := load(t, root)
	if len(cat.List()) != 1 || cat.List()[0].Name != "ok" {
		t.Fatalf("expected only 'ok' loaded, got %+v", cat.List())
	}
	q := cat.Quarantined()
	if len(q) != 1 || q[0].MountName != "linked" || q[0].Reason != ReasonInvalidSkill || q[0].SubReason != SubReasonSymlinkEscape {
		t.Fatalf("unexpected quarantine: %+v", q)
	}
}

func TestLoadDirLimits(t *testing.T) {
	md := manifest("limits", "d")
	nested := func(depth int) string {
		parts := make([]string, depth)
		for i := range parts {
			parts[i] = fmt.Sprintf("d%d", i)
		}
		return strings.Join(parts, "/")
	}

	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		sub   string // "" means healthy
	}{
		{"512 files ok", func(t *testing.T, dir string) {
			files := map[string]string{"SKILL.md": md}
			for i := range MaxFilesPerSkill - 1 {
				files[fmt.Sprintf("f/%03d.txt", i)] = "x"
			}
			writeSkill(t, dir, "s", files)
		}, ""},
		{"513 files", func(t *testing.T, dir string) {
			files := map[string]string{"SKILL.md": md}
			for i := range MaxFilesPerSkill {
				files[fmt.Sprintf("f/%03d.txt", i)] = "x"
			}
			writeSkill(t, dir, "s", files)
		}, SubReasonMaxFilesExceeded},
		{"16 MiB ok", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{
				"SKILL.md": md,
				"big.bin":  strings.Repeat("a", MaxBytesPerSkill-len(md)),
			})
		}, ""},
		{"16 MiB + 1", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{
				"SKILL.md": md,
				"big.bin":  strings.Repeat("a", MaxBytesPerSkill-len(md)+1),
			})
		}, SubReasonMaxSizeExceeded},
		{"depth 32 ok", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{"SKILL.md": md, nested(MaxDirDepth) + "/f": "x"})
		}, ""},
		{"depth 33", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{"SKILL.md": md, nested(MaxDirDepth+1) + "/f": "x"})
		}, SubReasonMaxDepthExceeded},
		{"2048 entries ok", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{"SKILL.md": md})
			for i := range MaxVisitedEntriesPerSkill - 2 { // "." + SKILL.md
				if err := os.Mkdir(filepath.Join(dir, "s", fmt.Sprintf("e%04d", i)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}, ""},
		{"too many empty dirs", func(t *testing.T, dir string) {
			writeSkill(t, dir, "s", map[string]string{"SKILL.md": md})
			for i := range MaxVisitedEntriesPerSkill {
				if err := os.Mkdir(filepath.Join(dir, "s", fmt.Sprintf("e%04d", i)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}, SubReasonMaxEntriesExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			if tc.sub == "" {
				cat := load(t, dir)
				if len(cat.List()) != 1 || len(cat.Quarantined()) != 0 {
					t.Fatalf("expected healthy skill, quarantined=%+v", cat.Quarantined())
				}
				return
			}
			expectQuarantine(t, dir, ReasonLimitExceeded, tc.sub)
		})
	}
}

func TestLoadDirInvalidSkills(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		sub   string // "" means healthy
	}{
		{"missing SKILL.md", map[string]string{"README.md": "x"}, SubReasonMissingSkillMD},
		{"lowercase skill.md is not SKILL.md", map[string]string{"skill.md": manifest("a", "d")}, SubReasonMissingSkillMD},
		{"binary SKILL.md", map[string]string{"SKILL.md": "---\nname: a\x00\n---\n"}, SubReasonBinarySkillMD},
		{"invalid utf8 SKILL.md", map[string]string{"SKILL.md": "---\nname: \xff\n---\n"}, SubReasonBinarySkillMD},
		{"no frontmatter", map[string]string{"SKILL.md": "# hello\n"}, SubReasonInvalidFrontmatter},
		{"frontmatter not at byte 0", map[string]string{"SKILL.md": "\n" + manifest("a", "d")}, SubReasonInvalidFrontmatter},
		{"unterminated frontmatter", map[string]string{"SKILL.md": "---\nname: a\ndescription: d\n"}, SubReasonInvalidFrontmatter},
		{"empty frontmatter", map[string]string{"SKILL.md": "---\n---\nbody"}, SubReasonInvalidFrontmatter},
		{"invalid yaml", map[string]string{"SKILL.md": "---\nname: [a\n---\n"}, SubReasonInvalidFrontmatter},
		{"yaml list", map[string]string{"SKILL.md": "---\n- a\n---\n"}, SubReasonInvalidFrontmatter},
		{"inf", map[string]string{"SKILL.md": manifest("a", "d", "x: .inf")}, SubReasonInvalidFrontmatter},
		{"nan", map[string]string{"SKILL.md": manifest("a", "d", "x: .nan")}, SubReasonInvalidFrontmatter},
		{"int-keyed map", map[string]string{"SKILL.md": manifest("a", "d", "x:\n  1: one")}, SubReasonInvalidFrontmatter},
		{"int-keyed map in list", map[string]string{"SKILL.md": manifest("a", "d", "x:\n  - y:\n      2: two")}, SubReasonInvalidFrontmatter},
		{"missing name", map[string]string{"SKILL.md": "---\ndescription: d\n---\n"}, SubReasonInvalidFrontmatter},
		{"non-string name", map[string]string{"SKILL.md": "---\nname: 12\ndescription: d\n---\n"}, SubReasonInvalidFrontmatter},
		{"uppercase name", map[string]string{"SKILL.md": manifest("Foo", "d")}, SubReasonInvalidFrontmatter},
		{"consecutive hyphens", map[string]string{"SKILL.md": manifest("foo--bar", "d")}, SubReasonInvalidFrontmatter},
		{"leading hyphen", map[string]string{"SKILL.md": manifest("-foo", "d")}, SubReasonInvalidFrontmatter},
		{"trailing hyphen", map[string]string{"SKILL.md": manifest("foo-", "d")}, SubReasonInvalidFrontmatter},
		{"name 65 chars", map[string]string{"SKILL.md": manifest(strings.Repeat("a", 65), "d")}, SubReasonInvalidFrontmatter},
		{"name 64 chars", map[string]string{"SKILL.md": manifest(strings.Repeat("a", 64), "d")}, ""},
		{"missing description", map[string]string{"SKILL.md": "---\nname: a\n---\n"}, SubReasonInvalidFrontmatter},
		{"empty description", map[string]string{"SKILL.md": manifest("a", "''")}, SubReasonInvalidFrontmatter},
		{"whitespace description", map[string]string{"SKILL.md": manifest("a", "'  \t '")}, SubReasonInvalidFrontmatter},
		{"non-string description", map[string]string{"SKILL.md": manifest("a", "[x]")}, SubReasonInvalidFrontmatter},
		{"description 1025 runes", map[string]string{"SKILL.md": manifest("a", strings.Repeat("é", 1025))}, SubReasonInvalidFrontmatter},
		{"description 1024 runes", map[string]string{"SKILL.md": manifest("a", strings.Repeat("é", 1024))}, ""},
		{"crlf delimiters", map[string]string{"SKILL.md": "---\r\nname: a\r\ndescription: d\r\n---\r\nbody\r\n"}, ""},
		{"closing delimiter at EOF", map[string]string{"SKILL.md": "---\nname: a\ndescription: d\n---"}, ""},
		{"multibyte utf8", map[string]string{"SKILL.md": manifest("a", "Résumé 日本語 🚀")}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeSkill(t, dir, "s", tc.files)
			if tc.sub == "" {
				cat := load(t, dir)
				if len(cat.List()) != 1 {
					t.Fatalf("expected healthy skill, quarantined=%+v", cat.Quarantined())
				}
				return
			}
			expectQuarantine(t, dir, ReasonInvalidSkill, tc.sub)
		})
	}
}

func TestLoadDirSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		target string
		sub    string
	}{
		{"escaping absolute", outside, SubReasonSymlinkEscape},
		{"escaping relative", "../../../../../../../../etc/hosts", SubReasonSymlinkEscape},
		{"dangling", "missing", SubReasonSymlinkEscape},
		{"in-tree", "SKILL.md", SubReasonNonRegularFile},
		{"self cycle", "link", SubReasonSymlinkEscape},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeSkill(t, dir, "s", map[string]string{"SKILL.md": manifest("a", "d")})
			if err := os.Symlink(tc.target, filepath.Join(dir, "s", "link")); err != nil {
				t.Fatal(err)
			}
			expectQuarantine(t, dir, ReasonInvalidSkill, tc.sub)
		})
	}
}

func TestLoadDirNameCollision(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", map[string]string{"SKILL.md": manifest("shared", "one")})
	writeSkill(t, dir, "beta", map[string]string{"SKILL.md": manifest("shared", "two")})
	writeSkill(t, dir, "gamma", map[string]string{"SKILL.md": manifest("unrelated", "three")})
	cat := load(t, dir)
	list := cat.List()
	if len(list) != 1 || list[0].Name != "unrelated" {
		t.Fatalf("expected only 'unrelated' loaded, got %+v", list)
	}
	q := cat.Quarantined()
	if len(q) != 2 {
		t.Fatalf("expected 2 quarantined, got %+v", q)
	}
	for i, mount := range []string{"alpha", "beta"} {
		if q[i].MountName != mount || q[i].Reason != ReasonNameCollision || q[i].SubReason != SubReasonNameCollision {
			t.Fatalf("unexpected quarantine %+v", q[i])
		}
		if !strings.Contains(q[i].Detail, "alpha") || !strings.Contains(q[i].Detail, "beta") {
			t.Fatalf("detail should list all colliding mounts: %q", q[i].Detail)
		}
	}
	if _, ok := cat.GetByURI("skill://shared/SKILL.md"); ok {
		t.Fatalf("colliding skill must not be served")
	}
	if _, err := cat.ReadResource("skill://shared/SKILL.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("colliding skill resource must not be readable: %v", err)
	}
}

func TestLoadDirSorting(t *testing.T) {
	dir := t.TempDir()
	// Mount names are deliberately ordered differently from skill names.
	writeSkill(t, dir, "a-mount", map[string]string{"SKILL.md": manifest("zulu", "d")})
	writeSkill(t, dir, "b-mount", map[string]string{"SKILL.md": manifest("alpha", "d")})
	writeSkill(t, dir, "c-mount", map[string]string{"SKILL.md": manifest("mike", "d")})
	cat := load(t, dir)
	var names []string
	for _, s := range cat.List() {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "alpha,mike,zulu" {
		t.Fatalf("names = %v, want sorted", names)
	}
}

func TestCappedBuffer(t *testing.T) {
	c := &cappedBuffer{n: 4}
	for _, p := range []string{"ab", "cdef", "gh"} {
		if n, err := c.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if !bytes.Equal(c.buf, []byte("abcd")) {
		t.Fatalf("buf = %q", c.buf)
	}
}

func TestCloseIdempotent(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "s", map[string]string{"SKILL.md": manifest("a", "d")})
	cat, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.ReadResource("skill://a/SKILL.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read after close = %v, want ErrNotFound", err)
	}
}
