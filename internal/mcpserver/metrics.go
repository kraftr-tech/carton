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

package mcpserver

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kraftr-tech/carton/internal/skills"
)

// Metrics holds every bounded-cardinality Prometheus metric exported by carton-server.
type Metrics struct {
	registry          *prometheus.Registry
	requestsTotal     *prometheus.CounterVec
	requestDuration   *prometheus.HistogramVec
	httpResponseBytes prometheus.Histogram
	skillsLoaded      prometheus.Gauge
	skillsQuarantined *prometheus.GaugeVec
	toolCalls         *prometheus.CounterVec
}

// NewMetrics creates and registers all metrics on a dedicated registry.
func NewMetrics() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_requests_total",
			Help: "MCP requests received, by method and JSON-RPC error code.",
		}, []string{"mcp_method", "jsonrpc_error_code"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mcp_request_duration_seconds",
			Help:    "MCP request handling duration, by method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"mcp_method"}),
		httpResponseBytes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "http_response_bytes",
			Help:    "HTTP response body size on the MCP listener.",
			Buckets: []float64{1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 33554432},
		}),
		skillsLoaded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "carton_skills_loaded",
			Help: "Number of healthy skills served by this replica.",
		}),
		skillsQuarantined: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "carton_skills_quarantined",
			Help: "Number of quarantined skill directories, by coarse reason.",
		}, []string{"reason"}),
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_tool_calls_total",
			Help: "MCP tool calls, by tool and whether the call ended in an error.",
		}, []string{"tool", "is_error"}),
	}
	m.registry.MustRegister(m.requestsTotal, m.requestDuration, m.httpResponseBytes,
		m.skillsLoaded, m.skillsQuarantined, m.toolCalls)
	m.SetSkillsCounts(0, nil)
	return m
}

// Registry returns the dedicated Prometheus registry.
func (m *Metrics) Registry() *prometheus.Registry { return m.registry }

// ObserveMCPRequest records one MCP request.
func (m *Metrics) ObserveMCPRequest(method, errCode string, duration time.Duration) {
	m.requestsTotal.WithLabelValues(method, errCode).Inc()
	m.requestDuration.WithLabelValues(method).Observe(duration.Seconds())
}

// ObserveToolCall records one tools/call; tool must already be clamped.
func (m *Metrics) ObserveToolCall(tool string, isError bool) {
	m.toolCalls.WithLabelValues(tool, strconv.FormatBool(isError)).Inc()
}

// ObserveHTTPResponseBytes records the size of one HTTP response body.
func (m *Metrics) ObserveHTTPResponseBytes(n int64) {
	m.httpResponseBytes.Observe(float64(n))
}

// SetSkillsCounts sets the loaded gauge and every quarantine reason series
// (missing reasons are set to 0).
func (m *Metrics) SetSkillsCounts(loaded int, quarantined map[skills.QuarantineReason]int) {
	m.skillsLoaded.Set(float64(loaded))
	for _, r := range skills.AllQuarantineReasons {
		m.skillsQuarantined.WithLabelValues(string(r)).Set(float64(quarantined[r]))
	}
}
