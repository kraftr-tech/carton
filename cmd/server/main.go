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

// Command carton-server serves the SEP-2640 skills mounted under --skills-dir
// over stateless MCP Streamable HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kraftr-tech/carton/internal/httpserver"
	"github.com/kraftr-tech/carton/internal/mcpserver"
	"github.com/kraftr-tech/carton/internal/skills"
	"github.com/kraftr-tech/carton/internal/validation"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2

	mcpDrainTimeout   = 15 * time.Second
	adminDrainTimeout = 5 * time.Second
)

// onListening is a test hook called once both listeners are bound.
var onListening = func(_, _ net.Addr) {}

type config struct {
	skillsDir               string
	mcpAddr                 string
	adminAddr               string
	maxInFlight             int
	maxConcurrentLargeReads int
	compatTools             bool
	logLevel                slog.Level
}

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	var level string
	fs := flag.NewFlagSet("carton-server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.skillsDir, "skills-dir", "/skills", "directory containing one subdirectory per skill")
	fs.StringVar(&cfg.mcpAddr, "mcp-addr", ":8080", "MCP Streamable HTTP listen address")
	fs.StringVar(&cfg.adminAddr, "admin-addr", ":9090", "admin listen address (/healthz, /readyz, /metrics)")
	fs.IntVar(&cfg.maxInFlight, "max-in-flight", httpserver.DefaultMaxInFlight, "maximum concurrent MCP HTTP requests")
	fs.IntVar(&cfg.maxConcurrentLargeReads, "max-concurrent-large-reads", 2, "maximum concurrent reads of files > 256 KiB")
	fs.BoolVar(&cfg.compatTools, "compat-tools", true,
		"expose list_skills, get_skill and read_skill_file tools for MCP clients without SEP-2640 support")
	fs.StringVar(&level, "log-level", "info", "log level: debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.maxInFlight <= 0 {
		return cfg, errors.New("--max-in-flight must be > 0")
	}
	if cfg.maxConcurrentLargeReads <= 0 {
		return cfg, errors.New("--max-concurrent-large-reads must be > 0")
	}
	lvl, ok := logLevels[strings.ToLower(level)]
	if !ok {
		return cfg, fmt.Errorf("invalid --log-level %q (want debug, info, warn or error)", level)
	}
	cfg.logLevel = lvl
	return cfg, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run starts carton-server and blocks until ctx is cancelled or a listener fails.
// With "validate" as first argument it instead runs the one-shot validator.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "validate" {
		return runValidate(args[1:], stdout, stderr)
	}
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(stderr, "carton-server: %v\n", err)
		}
		return exitUsage
	}
	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.logLevel}))
	logger.Info("starting carton-server", slog.String("version", version),
		slog.String("skills_dir", cfg.skillsDir))
	metrics := mcpserver.NewMetrics()

	// Admin listener starts first so /healthz answers and /readyz reports 503
	// while skills are being indexed.
	admin := httpserver.NewAdminServer(cfg.adminAddr, metrics)
	adminLn, err := net.Listen("tcp", cfg.adminAddr)
	if err != nil {
		logger.Error("binding admin listener", slog.String("addr", cfg.adminAddr), slog.Any("error", err))
		return exitError
	}
	errc := make(chan error, 2)
	go func() { errc <- serveErr("admin", admin.Serve(adminLn)) }()
	shutdownAdmin := func() {
		sctx, cancel := context.WithTimeout(context.Background(), adminDrainTimeout)
		defer cancel()
		if err := admin.Shutdown(sctx); err != nil {
			logger.Error("shutting down admin listener", slog.Any("error", err))
		}
	}

	catalog, err := skills.LoadDir(cfg.skillsDir)
	if err != nil {
		logger.Error("loading skills", slog.Any("error", err))
		shutdownAdmin()
		return exitError
	}
	defer func() {
		if err := catalog.Close(); err != nil {
			logger.Error("closing catalog", slog.Any("error", err))
		}
	}()
	quarantined, loaded, counts := logCatalog(logger, catalog)
	metrics.SetSkillsCounts(len(loaded), counts)

	mcpSrv, err := mcpserver.New(catalog, mcpserver.Options{
		Version:                 version,
		MaxConcurrentLargeReads: cfg.maxConcurrentLargeReads,
		DisableCompatTools:      !cfg.compatTools,
		Metrics:                 metrics,
		Logger:                  logger,
	})
	if err != nil {
		logger.Error("building MCP server", slog.Any("error", err))
		shutdownAdmin()
		return exitError
	}
	httpSrv := httpserver.NewMCPServer(cfg.mcpAddr, mcpSrv,
		httpserver.MCPConfig{MaxInFlight: cfg.maxInFlight}, metrics, logger)
	ln, err := net.Listen("tcp", cfg.mcpAddr)
	if err != nil {
		logger.Error("binding MCP listener", slog.String("addr", cfg.mcpAddr), slog.Any("error", err))
		shutdownAdmin()
		return exitError
	}

	if len(quarantined) == 0 {
		admin.SetReady(true)
	} else {
		logger.Error("readiness withheld: quarantined skills present", slog.Int("quarantined", len(quarantined)))
	}
	logger.Info("serving",
		slog.String("mcp_addr", ln.Addr().String()),
		slog.String("admin_addr", adminLn.Addr().String()),
		slog.Int("skills_loaded", len(loaded)),
		slog.Int("skills_quarantined", len(quarantined)))
	go func() { errc <- serveErr("mcp", httpSrv.Serve(ln)) }()
	onListening(ln.Addr(), adminLn.Addr())

	code := exitOK
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errc:
		logger.Error("listener failed", slog.Any("error", err))
		code = exitError
	}

	admin.SetReady(false)
	sctx, cancel := context.WithTimeout(context.Background(), mcpDrainTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(sctx); err != nil {
		logger.Error("draining MCP listener", slog.Any("error", err))
		code = exitError
	}
	shutdownAdmin()
	logger.Info("stopped")
	return code
}

// logCatalog logs every loaded and quarantined skill and returns them with
// per-reason quarantine counts.
func logCatalog(logger *slog.Logger, catalog *skills.Catalog) (
	[]skills.QuarantinedSkill, []skills.SkillEntry, map[skills.QuarantineReason]int,
) {
	quarantined := catalog.Quarantined()
	counts := map[skills.QuarantineReason]int{}
	for _, q := range quarantined {
		counts[q.Reason]++
		logger.Error("skill quarantined",
			slog.String("mount_name", q.MountName),
			slog.String("reason", string(q.Reason)),
			slog.String("sub_reason", q.SubReason),
			slog.String("detail", q.Detail))
	}
	loaded := catalog.List()
	for _, s := range loaded {
		logger.Info("skill loaded",
			slog.String("mount_name", s.MountName),
			slog.String("skill_name", s.Name),
			slog.Int("resources", len(s.Resources)))
	}
	return quarantined, loaded, counts
}

// runValidate indexes --skills-dir once and writes a compact
// validation.Report to --report-file (the container termination message by
// default). carton-operator runs it in a validation Job per (Skill, version)
// and reads the report from the Pod status, without contacting the pod.
// Quarantined skills are a successful validation outcome (exit 0). It exits 1
// only if the directory cannot be indexed or the report cannot be written.
func runValidate(args []string, stdout, stderr io.Writer) int {
	var skillsDir, reportFile string
	fs := flag.NewFlagSet("carton-server validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&skillsDir, "skills-dir", "/skills", "directory containing one subdirectory per skill")
	fs.StringVar(&reportFile, "report-file", "/dev/termination-log", "file receiving the JSON validation report")
	if err := fs.Parse(args); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(stderr, "carton-server validate: %v\n", err)
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "carton-server validate: unexpected arguments: %v\n", fs.Args())
		return exitUsage
	}
	logger := slog.New(slog.NewJSONHandler(stdout, nil))
	logger.Info("validating skills", slog.String("version", version), slog.String("skills_dir", skillsDir))

	var report validation.Report
	code := exitOK
	catalog, err := skills.LoadDir(skillsDir)
	if err != nil {
		logger.Error("loading skills", slog.Any("error", err))
		report.Error = err.Error()
		code = exitError
	} else {
		quarantined, loaded, _ := logCatalog(logger, catalog)
		if err := catalog.Close(); err != nil {
			logger.Error("closing catalog", slog.Any("error", err))
		}
		report.Loaded = len(loaded)
		for _, l := range loaded {
			report.Skills = append(report.Skills, validation.Loaded{MountName: l.MountName, Name: l.Name})
		}
		report.QuarantinedCount = len(quarantined)
		for _, q := range quarantined {
			report.Quarantined = append(report.Quarantined, validation.Quarantined{
				MountName: q.MountName,
				Reason:    string(q.Reason),
				Detail:    q.Detail,
			})
		}
	}

	data, err := validation.Encode(report)
	if err == nil {
		err = os.WriteFile(reportFile, data, 0o600)
	}
	if err != nil {
		logger.Error("writing validation report", slog.String("report_file", reportFile), slog.Any("error", err))
		return exitError
	}
	logger.Info("validation complete",
		slog.Int("skills_loaded", report.Loaded),
		slog.Int("skills_quarantined", report.QuarantinedCount))
	return code
}

// serveErr annotates a non-graceful Serve error; graceful shutdown yields nil.
func serveErr(name string, err error) error {
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("%s listener: %w", name, err)
}
