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

// Package httpserver provides the MCP Streamable HTTP listener (with transport
// guardrails) and the separate admin listener (health, readiness, metrics).
package httpserver

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/kraftr-tech/carton/internal/mcpserver"
)

const (
	// MCPPath is the MCP Streamable HTTP endpoint.
	MCPPath = "/mcp"
	// MaxRequestBodyBytes caps POST /mcp request bodies.
	MaxRequestBodyBytes = 1 << 20
	// DefaultMaxInFlight is the default in-flight HTTP request cap.
	DefaultMaxInFlight = 16
)

// AdminServer serves /healthz, /readyz and /metrics on a dedicated listener.
type AdminServer struct {
	srv   *http.Server
	ready atomic.Bool
}

// NewAdminServer builds the admin listener. /readyz returns 503 until SetReady(true).
func NewAdminServer(addr string, m *mcpserver.Metrics) *AdminServer {
	a := &AdminServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !a.ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.Registry(), promhttp.HandlerOpts{}))
	a.srv = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return a
}

// Handler returns the admin HTTP handler.
func (a *AdminServer) Handler() http.Handler { return a.srv.Handler }

// SetReady flips the /readyz state.
func (a *AdminServer) SetReady(ready bool) { a.ready.Store(ready) }

// ListenAndServe binds the admin address and serves until Shutdown.
func (a *AdminServer) ListenAndServe() error { return a.srv.ListenAndServe() }

// Serve serves on an already bound listener until Shutdown.
func (a *AdminServer) Serve(ln net.Listener) error { return a.srv.Serve(ln) }

// Shutdown gracefully stops the admin listener.
func (a *AdminServer) Shutdown(ctx context.Context) error { return a.srv.Shutdown(ctx) }

// MCPConfig configures the MCP listener guardrails.
type MCPConfig struct {
	// MaxInFlight caps concurrent HTTP requests (default 16).
	MaxInFlight int
}

// NewMCPServer builds the MCP listener: stateless Streamable HTTP at /mcp,
// wrapped (outermost first) in access logging, Origin rejection and an
// in-flight concurrency semaphore.
func NewMCPServer(addr string, mcpSrv *mcp.Server, cfg MCPConfig, m *mcpserver.Metrics, logger *slog.Logger) *http.Server {
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = DefaultMaxInFlight
	}
	if logger == nil {
		logger = slog.Default()
	}
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv },
		&mcp.StreamableHTTPOptions{
			Stateless:           true,
			JSONResponse:        true,
			MaxRequestBodyBytes: MaxRequestBodyBytes,
			Logger:              logger,
		})
	mux := http.NewServeMux()
	mux.Handle(MCPPath, sdk)

	h := accessLog(m, logger, rejectOrigin(limitInFlight(cfg.MaxInFlight, logger, mux)))
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// countingWriter records status and body bytes written.
type countingWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (c *countingWriter) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.bytes += int64(n)
	return n, err
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func accessLog(m *mcpserver.Metrics, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cw := &countingWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(cw, r)
		m.ObserveHTTPResponseBytes(cw.bytes)
		logger.LogAttrs(r.Context(), slog.LevelInfo, "http request",
			slog.String("http_method", r.Method),
			slog.String("http_path", r.URL.Path),
			slog.Int("http_status", cw.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.Int64("response_bytes", cw.bytes),
			slog.String("user_agent", r.UserAgent()),
		)
	})
}

// rejectOrigin blocks browser-originated (cross-origin) requests.
func rejectOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "Forbidden: Origin header not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// limitInFlight rejects requests with 503 when maxInFlight are already in progress.
func limitInFlight(maxInFlight int, logger *slog.Logger, next http.Handler) http.Handler {
	sem := make(chan struct{}, maxInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			logger.LogAttrs(r.Context(), slog.LevelWarn, "rejecting request: in-flight limit reached",
				slog.Int("max_in_flight", maxInFlight))
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		}
	})
}
