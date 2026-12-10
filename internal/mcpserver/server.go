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

// Package mcpserver implements the SEP-2640 (io.modelcontextprotocol/skills)
// MCP protocol layer on top of an immutable skills.Catalog.
package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kraftr-tech/carton/internal/skills"
)

const (
	// LargeReadThresholdBytes is the size above which resources/read must
	// acquire a large-read slot.
	LargeReadThresholdBytes = 256 << 10
	// CodeServerBusy is returned when the large-read semaphore cannot be acquired.
	CodeServerBusy = -32000
	// ResourceTemplateName is the name of the skill resource template.
	ResourceTemplateName = "skill-resource"
	// ResourceTemplateURI is the URI template matching every skill resource.
	ResourceTemplateURI = "skill://{name}/{+path}"

	errCodeNone     = "none"
	methodUnknown   = "unknown"
	maxLogFieldLen  = 256
	defaultVersion  = "dev"
	defaultReadWait = 5 * time.Second
)

// knownMethods bounds the cardinality of the mcp_method metric label.
var knownMethods = map[string]bool{
	"initialize":                true,
	"server/discover":           true,
	"subscriptions/listen":      true,
	"notifications/initialized": true,
	"notifications/cancelled":   true,
	MethodSkillsList:            true,
	MethodSkillsGet:             true,
	"resources/read":            true,
	"resources/list":            true,
	"resources/templates/list":  true,
	"tools/list":                true,
	"tools/call":                true,
	"ping":                      true,
}

// Options configures the MCP server.
type Options struct {
	// Version is reported in serverInfo (default "dev").
	Version string
	// MaxConcurrentLargeReads bounds concurrent reads of files > 256 KiB (default 2).
	MaxConcurrentLargeReads int
	// ReadSemaphoreTimeout bounds the wait for a large-read slot (default 5s).
	ReadSemaphoreTimeout time.Duration
	// PageSize is the skills/list page size (default and maximum 25).
	PageSize int
	// Metrics receives request telemetry (default: a fresh, unexported registry).
	Metrics *Metrics
	// Logger receives structured request logs (default slog.Default()).
	Logger *slog.Logger
	// DisableCompatTools removes the list_skills, get_skill and
	// read_skill_file tools and the server instructions (default: enabled).
	DisableCompatTools bool
}

func (o *Options) setDefaults() {
	if o.Version == "" {
		o.Version = defaultVersion
	}
	if o.MaxConcurrentLargeReads <= 0 {
		o.MaxConcurrentLargeReads = 2
	}
	if o.ReadSemaphoreTimeout <= 0 {
		o.ReadSemaphoreTimeout = defaultReadWait
	}
	if o.PageSize <= 0 || o.PageSize > DefaultPageSize {
		o.PageSize = DefaultPageSize
	}
	if o.Metrics == nil {
		o.Metrics = NewMetrics()
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

type handler struct {
	catalog    *skills.Catalog
	opts       Options
	largeReads chan struct{}
}

// New builds an MCP server serving catalog over SEP-2640.
func New(catalog *skills.Catalog, opts Options) (*mcp.Server, error) {
	if catalog == nil {
		return nil, errors.New("mcpserver: nil catalog")
	}
	opts.setDefaults()
	h := &handler{
		catalog:    catalog,
		opts:       opts,
		largeReads: make(chan struct{}, opts.MaxConcurrentLargeReads),
	}

	caps := &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{}}
	caps.AddExtension(ExtensionName, map[string]any{})
	srvOpts := &mcp.ServerOptions{Capabilities: caps, Logger: opts.Logger}
	if !opts.DisableCompatTools {
		caps.Tools = &mcp.ToolCapabilities{}
		srvOpts.Instructions = ServerInstructions
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "carton-server", Version: opts.Version}, srvOpts)
	s.AddReceivingMiddleware(h.telemetry)

	if err := mcp.AddReceivingCustomMethod(s, MethodSkillsList, h.skillsList); err != nil {
		return nil, fmt.Errorf("mcpserver: registering %s: %w", MethodSkillsList, err)
	}
	if err := mcp.AddReceivingCustomMethod(s, MethodSkillsGet, h.skillsGet); err != nil {
		return nil, fmt.Errorf("mcpserver: registering %s: %w", MethodSkillsGet, err)
	}
	s.AddResourceTemplate(&mcp.ResourceTemplate{
		Name:        ResourceTemplateName,
		URITemplate: ResourceTemplateURI,
		Description: "Files of SEP-2640 skills served by this catalog.",
	}, h.readResource)
	// List each skill's entrypoint so resource-aware clients without SEP-2640
	// can discover skills; supporting files stay reachable via the template.
	for _, sk := range catalog.List() {
		r := &mcp.Resource{URI: sk.URI, Name: sk.Name, Description: sk.Description, MIMEType: "text/markdown"}
		if entry, ok := catalog.ResourceByURI(sk.URI); ok {
			r.Size = entry.Size
		}
		s.AddResource(r, h.readResource)
	}
	if !opts.DisableCompatTools {
		h.registerTools(s)
	}
	return s, nil
}

func invalidParams(format string, args ...any) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// ClampMethod maps method to itself if known, else "unknown".
func ClampMethod(method string) string {
	if knownMethods[method] {
		return method
	}
	return methodUnknown
}

// ErrorCode formats err as a bounded jsonrpc_error_code label value.
func ErrorCode(err error) string {
	if err == nil {
		return errCodeNone
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return strconv.FormatInt(rpcErr.Code, 10)
	}
	return strconv.Itoa(jsonrpc.CodeInternalError)
}

func truncate(s string) string {
	if len(s) > maxLogFieldLen {
		return s[:maxLogFieldLen]
	}
	return s
}

// skillNameFromURI returns the authority of a skill:// URI.
func skillNameFromURI(uri string) string {
	rest, ok := strings.CutPrefix(uri, skills.URIScheme+"://")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	return name
}

func (h *handler) telemetry(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		start := time.Now()
		res, err := next(ctx, method, req)
		elapsed := time.Since(start)

		label := ClampMethod(method)
		code := ErrorCode(err)
		h.opts.Metrics.ObserveMCPRequest(label, code, elapsed)

		var uri, skillName string
		var call *toolCall
		switch p := req.GetParams().(type) {
		case *SkillsGetParams:
			uri = p.URI
		case *mcp.ReadResourceParams:
			uri = p.URI
		case *mcp.CallToolParamsRaw:
			call = newToolCall(p, res, err)
			uri, skillName = call.uri, call.skillName
			h.opts.Metrics.ObserveToolCall(call.tool, call.isError)
		}
		if skillName == "" {
			skillName = skillNameFromURI(uri)
		}
		attrs := []slog.Attr{
			slog.String("mcp_method", label),
			slog.String("jsonrpc_error_code", code),
			slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
		}
		if call != nil {
			attrs = append(attrs,
				slog.String("tool_name", call.tool),
				slog.Bool("tool_is_error", call.isError))
		}
		if skillName != "" {
			attrs = append(attrs, slog.String("skill_name", truncate(skillName)))
		}
		if uri != "" {
			attrs = append(attrs, slog.String("skill_uri", truncate(uri)))
		}
		level := slog.LevelInfo
		if err != nil {
			level = slog.LevelWarn
			attrs = append(attrs, slog.String("error", truncate(err.Error())))
		}
		h.opts.Logger.LogAttrs(ctx, level, "mcp request", attrs...)
		return res, err
	}
}

func toWire(s skills.SkillEntry) WireSkill {
	res := make([]WireResource, 0, len(s.Resources))
	for _, r := range s.Resources {
		res = append(res, WireResource{URI: r.URI, Digest: r.SHA256, Size: r.Size})
	}
	fm := s.Frontmatter
	if fm == nil {
		fm = map[string]any{}
	}
	return WireSkill{URI: s.URI, Frontmatter: fm, Resources: res}
}

// EncodeCursor encodes a skills/list offset as an opaque cursor.
func EncodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, invalidParams("invalid cursor")
	}
	off, err := strconv.Atoi(string(raw))
	if err != nil || off < 0 {
		return 0, invalidParams("invalid cursor")
	}
	return off, nil
}

func (h *handler) skillsList(_ context.Context, _ *mcp.ServerSession, p *SkillsListParams) (*SkillsListResult, error) {
	var cursor string
	if p != nil {
		cursor = p.Cursor
	}
	page, next, err := h.page(cursor)
	if err != nil {
		return nil, err
	}
	res := &SkillsListResult{
		ResultType: ResultTypeComplete,
		Skills:     make([]WireSkill, 0, len(page)),
		NextCursor: next,
		TTLMs:      DefaultTTLMs,
		CacheScope: CacheScopePublic,
	}
	for _, s := range page {
		res.Skills = append(res.Skills, toWire(s))
	}
	return res, nil
}

// page returns the skills of the page starting at cursor and the cursor of
// the next page ("" when none remain).
func (h *handler) page(cursor string) ([]skills.SkillEntry, string, error) {
	off, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	all := h.catalog.List()
	if off >= len(all) {
		return nil, "", nil
	}
	end := min(off+h.opts.PageSize, len(all))
	var next string
	if end < len(all) {
		next = EncodeCursor(end)
	}
	return all[off:end], next, nil
}

func (h *handler) skillsGet(_ context.Context, _ *mcp.ServerSession, p *SkillsGetParams) (*SkillsGetResult, error) {
	if p == nil || p.URI == "" {
		return nil, invalidParams("missing uri")
	}
	s, ok := h.catalog.GetByURI(p.URI)
	if !ok {
		return nil, invalidParams("skill not found: %s", truncate(p.URI))
	}
	return &SkillsGetResult{
		ResultType: ResultTypeComplete,
		Skill:      toWire(s),
		TTLMs:      DefaultTTLMs,
		CacheScope: CacheScopePublic,
	}, nil
}

func (h *handler) acquireLargeRead(ctx context.Context) (func(), error) {
	t := time.NewTimer(h.opts.ReadSemaphoreTimeout)
	defer t.Stop()
	select {
	case h.largeReads <- struct{}{}:
		return func() { <-h.largeReads }, nil
	case <-t.C:
	case <-ctx.Done():
	}
	return nil, &jsonrpc.Error{Code: CodeServerBusy, Message: "server busy"}
}

// readFile reads uri, holding a large-read slot for files above
// LargeReadThresholdBytes. Unknown URIs return skills.ErrNotFound; a saturated
// semaphore returns a CodeServerBusy *jsonrpc.Error.
func (h *handler) readFile(ctx context.Context, uri string) (*mcp.ResourceContents, error) {
	entry, ok := h.catalog.ResourceByURI(uri)
	if !ok {
		return nil, skills.ErrNotFound
	}
	if entry.Size > LargeReadThresholdBytes {
		release, err := h.acquireLargeRead(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	data, err := h.catalog.ReadResource(uri)
	if err != nil {
		return nil, err
	}
	c := &mcp.ResourceContents{URI: uri, MIMEType: entry.MIMEType}
	if entry.IsText {
		c.Text = string(data)
	} else {
		c.Blob = data
	}
	return c, nil
}

func (h *handler) readResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	c, err := h.readFile(ctx, uri)
	if err != nil {
		if errors.Is(err, skills.ErrNotFound) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{c}}, nil
}
