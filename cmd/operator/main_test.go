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
	"errors"
	"io"
	"testing"

	"k8s.io/client-go/rest"
)

func TestParseFlags(t *testing.T) {
	t.Run("rejects invalid flags and missing required flags", func(t *testing.T) {
		cases := [][]string{
			{},
			{"--server-image="},
			{"--server-image=   "},
			{"--server-image=ghcr.io/kraftr-tech/carton-server:dev", "--server-log-level=trace"},
			{"--server-image=ghcr.io/kraftr-tech/carton-server:dev", "--unknown"},
			{"--server-image=ghcr.io/kraftr-tech/carton-server:dev", "extra-arg"},
			{"-h"},
		}
		for _, args := range cases {
			var stderr bytes.Buffer
			if code := run(context.Background(), args, io.Discard, &stderr, func() (*rest.Config, error) {
				t.Fatal("getConfig must not be called on flag parse error")
				return nil, nil
			}); code != exitUsage {
				t.Errorf("run(%v) = %d, want %d (stderr: %s)", args, code, exitUsage, stderr.String())
			}
		}
	})

	t.Run("accepts defaults and case-insensitive log level", func(t *testing.T) {
		cfg, err := parseFlags([]string{
			"--server-image=ghcr.io/kraftr-tech/carton-server:dev",
			"--server-log-level=DEBUG",
		}, io.Discard)
		if err != nil {
			t.Fatalf("parseFlags: %v", err)
		}
		if cfg.metricsBindAddress != ":8080" ||
			cfg.healthProbeBindAddress != ":8081" ||
			cfg.leaderElect ||
			cfg.serverImage != "ghcr.io/kraftr-tech/carton-server:dev" ||
			cfg.serverLogLevel != "debug" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("accepts all valid log levels and overrides", func(t *testing.T) {
		for _, lvl := range []string{"debug", "info", "warn", "error", "WARN"} {
			cfg, err := parseFlags([]string{
				"--metrics-bind-address=0",
				"--health-probe-bind-address=:9091",
				"--leader-elect=true",
				"--server-image=example.com/carton-server:v1",
				"--server-log-level=" + lvl,
			}, io.Discard)
			if err != nil {
				t.Fatalf("parseFlags(%s): %v", lvl, err)
			}
			if !cfg.leaderElect || cfg.metricsBindAddress != "0" || cfg.healthProbeBindAddress != ":9091" {
				t.Fatalf("unexpected config: %+v", cfg)
			}
		}
	})
}

func TestRunConfigError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(
		context.Background(),
		[]string{"--server-image=ghcr.io/kraftr-tech/carton-server:dev"},
		&stdout,
		&stderr,
		func() (*rest.Config, error) {
			return nil, errors.New("no kubeconfig")
		},
	)
	if code != exitError {
		t.Fatalf("run() = %d, want %d", code, exitError)
	}
}

func TestNewScheme(t *testing.T) {
	s, err := newScheme()
	if err != nil {
		t.Fatalf("newScheme: %v", err)
	}
	if s == nil {
		t.Fatal("expected non-nil scheme")
	}
}
