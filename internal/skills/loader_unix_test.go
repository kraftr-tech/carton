//go:build unix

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
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestLoadDirFIFO(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "s", map[string]string{"SKILL.md": manifest("a", "d")})
	if err := syscall.Mkfifo(filepath.Join(dir, "s", "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	expectQuarantine(t, dir, ReasonInvalidSkill, SubReasonNonRegularFile)
}

func TestLoadDirUnreadableSkillDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed for root")
	}
	dir := t.TempDir()
	writeSkill(t, dir, "s", map[string]string{"SKILL.md": manifest("a", "d")})
	if err := os.Chmod(filepath.Join(dir, "s", "SKILL.md"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "s", "SKILL.md"), 0o644) })
	expectQuarantine(t, dir, ReasonIOError, SubReasonIOError)
}
