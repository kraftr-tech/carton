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

// Command carton-operator runs the Kubernetes operator managing SkillCatalog
// and SkillBinding resources in mcp.kraftr.tech/v1alpha1.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mcpv1alpha1 "github.com/kraftr-tech/carton/api/v1alpha1"
	"github.com/kraftr-tech/carton/internal/controller"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2

	leaderElectionID = "carton.mcp.kraftr.tech"
	eventRecorderID  = "carton-operator"
)

var validLogLevels = map[string]struct{}{
	"debug": {},
	"info":  {},
	"warn":  {},
	"error": {},
}

type config struct {
	metricsBindAddress     string
	healthProbeBindAddress string
	leaderElect            bool
	serverImage            string
	serverLogLevel         string
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var cfg config
	var level string

	fs := flag.NewFlagSet("carton-operator", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.metricsBindAddress, "metrics-bind-address", ":8080", "address the metrics endpoint binds to (0 disables)")
	fs.StringVar(&cfg.healthProbeBindAddress, "health-probe-bind-address", ":8081", "address the health probe endpoint binds to (0 disables)")
	fs.BoolVar(&cfg.leaderElect, "leader-elect", false, "enable leader election for controller manager")
	fs.StringVar(&cfg.serverImage, "server-image", "", "container image used for managed carton-server Deployments (required)")
	fs.StringVar(&level, "server-log-level", "info", "log level passed to carton-server pods: debug, info, warn or error")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	cfg.serverImage = strings.TrimSpace(cfg.serverImage)
	if cfg.serverImage == "" {
		return cfg, errors.New("--server-image is required")
	}

	normalizedLevel := strings.ToLower(strings.TrimSpace(level))
	if _, ok := validLogLevels[normalizedLevel]; !ok {
		return cfg, fmt.Errorf("invalid --server-log-level %q (want debug, info, warn or error)", level)
	}
	cfg.serverLogLevel = normalizedLevel

	return cfg, nil
}

func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("adding client-go scheme: %w", err)
	}
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("adding mcp.kraftr.tech/v1alpha1 scheme: %w", err)
	}
	return scheme, nil
}

func newManager(restCfg *rest.Config, cfg config, scheme *runtime.Scheme) (ctrl.Manager, error) {
	managedSelector := labels.SelectorFromSet(labels.Set{
		controller.ManagedByLabel: controller.ManagedByValue,
	})

	// Only Secrets explicitly opted in for Skill pulls are cached.
	pullSecretSelector := labels.SelectorFromSet(labels.Set{
		controller.SkillPullSecretLabel: controller.SkillPullSecretLabelValue,
	})

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.metricsBindAddress},
		HealthProbeBindAddress: cfg.healthProbeBindAddress,
		LeaderElection:         cfg.leaderElect,
		LeaderElectionID:       leaderElectionID,
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&appsv1.Deployment{}: {Label: managedSelector},
				&corev1.Service{}:    {Label: managedSelector},
				// Skill validation Jobs and their pods, read for validation reports.
				&batchv1.Job{}:   {Label: managedSelector},
				&corev1.Pod{}:    {Label: managedSelector},
				&corev1.Secret{}: {Label: pullSecretSelector},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("creating manager: %w", err)
	}

	recorder := mgr.GetEventRecorder(eventRecorderID)

	if err := (&controller.SkillCatalogReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Recorder:       recorder,
		ServerImage:    cfg.serverImage,
		ServerLogLevel: cfg.serverLogLevel,
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("setting up SkillCatalog controller: %w", err)
	}

	if err := (&controller.SkillReconciler{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Recorder:    recorder,
		ServerImage: cfg.serverImage,
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("setting up Skill controller: %w", err)
	}

	if err := (&controller.SkillBindingReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: recorder,
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("setting up SkillBinding controller: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("setting up healthz check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("setting up readyz check: %w", err)
	}

	return mgr, nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getConfig func() (*rest.Config, error)) int {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(stderr, "carton-operator: %v\n", err)
		}
		return exitUsage
	}

	slogger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctrl.SetLogger(logr.FromSlogHandler(slogger.Handler()))

	scheme, err := newScheme()
	if err != nil {
		slogger.Error("initializing scheme", slog.Any("error", err))
		return exitError
	}

	restCfg, err := getConfig()
	if err != nil {
		slogger.Error("loading Kubernetes client config", slog.Any("error", err))
		return exitError
	}

	mgr, err := newManager(restCfg, cfg, scheme)
	if err != nil {
		slogger.Error("initializing operator manager", slog.Any("error", err))
		return exitError
	}

	slogger.Info("starting carton-operator",
		slog.String("version", version),
		slog.String("server_image", cfg.serverImage),
		slog.String("server_log_level", cfg.serverLogLevel),
		slog.Bool("leader_elect", cfg.leaderElect))

	if err := mgr.Start(ctx); err != nil {
		slogger.Error("running manager", slog.Any("error", err))
		return exitError
	}
	return exitOK
}

func main() {
	os.Exit(run(ctrl.SetupSignalHandler(), os.Args[1:], os.Stdout, os.Stderr, ctrl.GetConfig))
}
