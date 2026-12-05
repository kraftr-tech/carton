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
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	sniffLen           = 512
	mimeOctetStream    = "application/octet-stream"
	frontmatterDelimit = "---"
)

var nameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// textApplicationTypes are application/* media types registered for text
// formats; they are downgraded to application/octet-stream when content is binary.
var textApplicationTypes = map[string]bool{
	"application/yaml": true,
	"application/json": true,
	"application/sql":  true,
	"application/toml": true,
	"application/xml":  true,
}

func init() {
	for ext, typ := range map[string]string{
		".md":   "text/markdown",
		".yaml": "application/yaml",
		".yml":  "application/yaml",
		".json": "application/json",
		".txt":  "text/plain",
		".sh":   "text/x-shellscript",
		".py":   "text/x-python",
		".sql":  "application/sql",
		".toml": "application/toml",
		".xml":  "application/xml",
		".csv":  "text/csv",
	} {
		if err := mime.AddExtensionType(ext, typ); err != nil {
			panic(fmt.Sprintf("skills: registering MIME type for %s: %v", ext, err))
		}
	}
}

// quarantineError aborts a skill scan and carries its quarantine diagnosis.
type quarantineError struct {
	reason QuarantineReason
	sub    string
	detail string
}

func (e *quarantineError) Error() string {
	return fmt.Sprintf("%s/%s: %s", e.reason, e.sub, e.detail)
}

func quarantinef(reason QuarantineReason, sub, format string, args ...any) *quarantineError {
	return &quarantineError{reason: reason, sub: sub, detail: fmt.Sprintf(format, args...)}
}

type scannedSkill struct {
	entry SkillEntry
	root  *os.Root
}

// LoadDir indexes every immediate subdirectory of rootDir as a skill. A missing
// rootDir yields an empty catalog. Invalid skills are quarantined rather than
// returned as errors; only failure to enumerate rootDir itself is an error.
func LoadDir(rootDir string) (*Catalog, error) {
	cat := emptyCatalog()
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cat, nil
		}
		return nil, fmt.Errorf("skills: reading skills dir %q: %w", rootDir, err)
	}

	var healthy []scannedSkill
	for _, e := range entries {
		mount := e.Name()
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			cat.quarantined = append(cat.quarantined, QuarantinedSkill{
				MountName: mount,
				Reason:    ReasonInvalidSkill,
				SubReason: SubReasonSymlinkEscape,
				Detail:    "top-level skill directory is a symlink",
			})
		case e.IsDir():
			s, qerr := scanSkill(filepath.Join(rootDir, mount), mount)
			if qerr != nil {
				cat.quarantined = append(cat.quarantined, QuarantinedSkill{
					MountName: mount,
					Reason:    qerr.reason,
					SubReason: qerr.sub,
					Detail:    qerr.detail,
				})
				continue
			}
			healthy = append(healthy, s)
		default:
			// Ignore stray regular files such as .DS_Store.
		}
	}

	// Deterministic anti-shadowing: quarantine every member of a name collision.
	groups := map[string][]int{}
	for i, s := range healthy {
		groups[s.entry.Name] = append(groups[s.entry.Name], i)
	}
	for _, s := range healthy {
		group := groups[s.entry.Name]
		if len(group) > 1 {
			mounts := make([]string, 0, len(group))
			for _, j := range group {
				mounts = append(mounts, healthy[j].entry.MountName)
			}
			_ = s.root.Close()
			cat.quarantined = append(cat.quarantined, QuarantinedSkill{
				MountName: s.entry.MountName,
				Reason:    ReasonNameCollision,
				SubReason: SubReasonNameCollision,
				Detail: fmt.Sprintf("frontmatter.name %q is declared by mounts: %s",
					s.entry.Name, strings.Join(mounts, ", ")),
			})
			continue
		}
		cat.skills = append(cat.skills, s.entry)
		cat.roots[s.entry.MountName] = s.root
	}

	slices.SortFunc(cat.skills, func(a, b SkillEntry) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(cat.quarantined, func(a, b QuarantinedSkill) int {
		return strings.Compare(a.MountName, b.MountName)
	})
	for i, s := range cat.skills {
		cat.byURI[s.URI] = i
		for _, r := range s.Resources {
			cat.resources[r.URI] = resourceRef{entry: r, mount: s.MountName}
		}
	}
	return cat, nil
}

// scanSkill validates one skill directory. On success the returned root is
// retained by the caller; on quarantine it is already closed.
func scanSkill(dir, mount string) (scannedSkill, *quarantineError) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return scannedSkill{}, quarantinef(ReasonIOError, SubReasonIOError, "opening skill directory: %v", err)
	}
	entry, qerr := indexSkill(root, mount)
	if qerr != nil {
		_ = root.Close()
		return scannedSkill{}, qerr
	}
	return scannedSkill{entry: entry, root: root}, nil
}

type fileInfo struct {
	relPath string
	sum     string
	size    int64
	isText  bool
	mime    string
}

func indexSkill(root *os.Root, mount string) (SkillEntry, *quarantineError) {
	var (
		visited int
		nFiles  int
		nBytes  int64
		files   []fileInfo
	)
	walkErr := fs.WalkDir(root.FS(), ".", func(relPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return quarantinef(ReasonIOError, SubReasonIOError, "walking %q: %v", relPath, err)
		}
		visited++
		if visited > MaxVisitedEntriesPerSkill {
			return quarantinef(ReasonLimitExceeded, SubReasonMaxEntriesExceeded,
				"more than %d filesystem entries", MaxVisitedEntriesPerSkill)
		}
		if depth := strings.Count(relPath, "/"); depth > MaxDirDepth {
			return quarantinef(ReasonLimitExceeded, SubReasonMaxDepthExceeded,
				"%q exceeds max directory depth %d", relPath, MaxDirDepth)
		}
		typ := d.Type()
		switch {
		case typ&fs.ModeSymlink != 0:
			if _, statErr := root.Stat(relPath); statErr == nil {
				return quarantinef(ReasonInvalidSkill, SubReasonNonRegularFile, "%q is an in-tree symlink", relPath)
			}
			return quarantinef(ReasonInvalidSkill, SubReasonSymlinkEscape,
				"%q is an escaping, dangling or cyclic symlink", relPath)
		case typ.IsDir():
			return nil
		case typ.IsRegular():
			nFiles++
			if nFiles > MaxFilesPerSkill {
				return quarantinef(ReasonLimitExceeded, SubReasonMaxFilesExceeded,
					"more than %d regular files", MaxFilesPerSkill)
			}
			fi, qerr := inspectFile(root, relPath, MaxBytesPerSkill-nBytes)
			if qerr != nil {
				return qerr
			}
			nBytes += fi.size
			files = append(files, fi)
			return nil
		default:
			return quarantinef(ReasonInvalidSkill, SubReasonNonRegularFile,
				"%q is not a regular file or directory (mode %s)", relPath, typ)
		}
	})
	if walkErr != nil {
		var qerr *quarantineError
		if errors.As(walkErr, &qerr) {
			return SkillEntry{}, qerr
		}
		return SkillEntry{}, quarantinef(ReasonIOError, SubReasonIOError, "walking skill: %v", walkErr)
	}

	idx := slices.IndexFunc(files, func(f fileInfo) bool { return f.relPath == SkillManifest })
	if idx < 0 {
		return SkillEntry{}, quarantinef(ReasonInvalidSkill, SubReasonMissingSkillMD, "%s not found", SkillManifest)
	}
	if !files[idx].isText {
		return SkillEntry{}, quarantinef(ReasonInvalidSkill, SubReasonBinarySkillMD,
			"%s is not valid UTF-8 text", SkillManifest)
	}
	manifest, err := root.ReadFile(SkillManifest)
	if err != nil {
		return SkillEntry{}, quarantinef(ReasonIOError, SubReasonIOError, "reading %s: %v", SkillManifest, err)
	}
	fm, name, desc, qerr := parseManifest(manifest)
	if qerr != nil {
		return SkillEntry{}, qerr
	}

	resources := make([]ResourceEntry, 0, len(files))
	for _, f := range files {
		resources = append(resources, ResourceEntry{
			URI:      ResourceURI(name, f.relPath),
			RelPath:  f.relPath,
			SHA256:   f.sum,
			Size:     f.size,
			MIMEType: f.mime,
			IsText:   f.isText,
		})
	}
	slices.SortFunc(resources, func(a, b ResourceEntry) int { return strings.Compare(a.URI, b.URI) })

	return SkillEntry{
		MountName:   mount,
		Name:        name,
		Description: desc,
		Frontmatter: fm,
		URI:         ResourceURI(name, SkillManifest),
		Resources:   resources,
	}, nil
}

// ResourceURI builds skill://<name>/<relpath>, percent-encoding each segment.
func ResourceURI(name, relPath string) string {
	segs := strings.Split(filepath.ToSlash(relPath), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return URIScheme + "://" + name + "/" + strings.Join(segs, "/")
}

// cappedBuffer keeps the first n bytes written to it.
type cappedBuffer struct {
	buf []byte
	n   int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.n - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// inspectFile streams a file once to hash it, measure it, classify it as UTF-8
// text, and detect its MIME type, rejecting it if it exceeds remaining bytes.
func inspectFile(root *os.Root, relPath string, remaining int64) (fileInfo, *quarantineError) {
	f, err := root.Open(relPath)
	if err != nil {
		return fileInfo{}, quarantinef(ReasonIOError, SubReasonIOError, "opening %q: %v", relPath, err)
	}
	defer func() { _ = f.Close() }()
	if st, err := f.Stat(); err != nil {
		return fileInfo{}, quarantinef(ReasonIOError, SubReasonIOError, "stat %q: %v", relPath, err)
	} else if !st.Mode().IsRegular() {
		return fileInfo{}, quarantinef(ReasonInvalidSkill, SubReasonNonRegularFile, "%q is not a regular file", relPath)
	}

	h := sha256.New()
	sniff := &cappedBuffer{n: sniffLen}
	br := bufio.NewReader(io.TeeReader(io.LimitReader(f, remaining+1), io.MultiWriter(h, sniff)))
	var size int64
	isText := true
	for isText {
		r, n, err := br.ReadRune()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fileInfo{}, quarantinef(ReasonIOError, SubReasonIOError, "reading %q: %v", relPath, err)
		}
		size += int64(n)
		if r == 0 || (r == utf8.RuneError && n == 1) {
			isText = false
		}
	}
	if !isText {
		n, err := io.Copy(io.Discard, br)
		if err != nil {
			return fileInfo{}, quarantinef(ReasonIOError, SubReasonIOError, "reading %q: %v", relPath, err)
		}
		size += n
	}
	if size > remaining {
		return fileInfo{}, quarantinef(ReasonLimitExceeded, SubReasonMaxSizeExceeded,
			"cumulative size exceeds %d bytes at %q", MaxBytesPerSkill, relPath)
	}
	return fileInfo{
		relPath: relPath,
		sum:     "sha256:" + hex.EncodeToString(h.Sum(nil)),
		size:    size,
		isText:  isText,
		mime:    detectMIME(relPath, sniff.buf, isText),
	}, nil
}

func detectMIME(relPath string, sniff []byte, isText bool) string {
	t := mime.TypeByExtension(strings.ToLower(filepath.Ext(relPath)))
	if t == "" {
		t = http.DetectContentType(sniff)
	}
	mt, _, err := mime.ParseMediaType(t)
	if err != nil {
		return mimeOctetStream
	}
	if !isText && (strings.HasPrefix(mt, "text/") || textApplicationTypes[mt]) {
		return mimeOctetStream
	}
	return mt
}

// splitFrontmatter returns the YAML between the leading and closing "---"
// delimiter lines, which must start at byte 0.
func splitFrontmatter(data []byte) ([]byte, bool) {
	var rest []byte
	switch {
	case bytes.HasPrefix(data, []byte(frontmatterDelimit+"\n")):
		rest = data[len(frontmatterDelimit)+1:]
	case bytes.HasPrefix(data, []byte(frontmatterDelimit+"\r\n")):
		rest = data[len(frontmatterDelimit)+2:]
	default:
		return nil, false
	}
	for off := 0; off <= len(rest); {
		var line []byte
		next := len(rest) + 1
		if i := bytes.IndexByte(rest[off:], '\n'); i >= 0 {
			line = rest[off : off+i]
			next = off + i + 1
		} else {
			line = rest[off:]
		}
		if string(bytes.TrimSuffix(line, []byte("\r"))) == frontmatterDelimit {
			return rest[:off], true
		}
		off = next
	}
	return nil, false
}

func parseManifest(data []byte) (map[string]any, string, string, *quarantineError) {
	invalid := func(format string, args ...any) (map[string]any, string, string, *quarantineError) {
		return nil, "", "", quarantinef(ReasonInvalidSkill, SubReasonInvalidFrontmatter, format, args...)
	}
	raw, ok := splitFrontmatter(data)
	if !ok {
		return invalid("%s must start with a '---' delimited YAML frontmatter block", SkillManifest)
	}
	var fm map[string]any
	if err := yaml.Unmarshal(raw, &fm); err != nil {
		return invalid("parsing frontmatter YAML: %v", err)
	}
	if fm == nil {
		return invalid("frontmatter is empty")
	}
	if err := checkStringKeys(fm); err != nil {
		return invalid("frontmatter is not JSON-serializable: %v", err)
	}
	if _, err := json.Marshal(fm); err != nil {
		return invalid("frontmatter is not JSON-serializable: %v", err)
	}
	name, ok := fm["name"].(string)
	if !ok || name == "" {
		return invalid("frontmatter.name must be a non-empty string")
	}
	if len(name) > MaxNameLen || !nameRE.MatchString(name) {
		return invalid("frontmatter.name %q must match %s and be at most %d characters",
			name, nameRE.String(), MaxNameLen)
	}
	desc, ok := fm["description"].(string)
	if !ok || strings.TrimSpace(desc) == "" {
		return invalid("frontmatter.description must be a non-empty string")
	}
	if n := utf8.RuneCountInString(desc); n > MaxDescriptionLen {
		return invalid("frontmatter.description has %d runes, max %d", n, MaxDescriptionLen)
	}
	return fm, name, desc, nil
}

// checkStringKeys rejects YAML mappings with non-string keys, which yaml.v3
// decodes as map[any]any and which have no faithful JSON object representation.
func checkStringKeys(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for _, e := range t {
			if err := checkStringKeys(e); err != nil {
				return err
			}
		}
	case map[any]any:
		return errors.New("mapping with non-string keys")
	case []any:
		for _, e := range t {
			if err := checkStringKeys(e); err != nil {
				return err
			}
		}
	}
	return nil
}
