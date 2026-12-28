// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/otelcol"

	"github.com/jaegertracing/jaeger/internal/jconfmap"
)

// Caller-supplied metrics search values. They stand in for a service name and a
// customer label a person typed into the metrics API. Nothing else in this test
// writes them, so a stored trace that contains them recovered that search.
const (
	metricsSearchService  = "payments-acme-tenant"
	metricsSearchCustomer = "cust-9f3a2c"
)

// TestMetricsQueryDoesNotPublishSearchInStoredTraces runs the query service the
// way config-spm.yaml does: a Prometheus metrics backend, no authenticator on
// the query port, and the process tracer exporting to the default OTLP gRPC
// port, which this process also receives. A metrics search must not leave the
// caller's service name or filter value in a trace that the unauthenticated
// trace API then returns.
func TestMetricsQueryDoesNotPublishSearchInStoredTraces(t *testing.T) {
	// jtracer reads these at process start of the exporter. Pin the defaults
	// the product uses when an operator has not pointed internal telemetry
	// somewhere else: plaintext gRPC to localhost:4317.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "")

	ln, err := net.Listen("tcp", "localhost:4317")
	require.NoError(t, err, "localhost:4317 must be free; the process tracer exports there with no endpoint configured")
	require.NoError(t, ln.Close())

	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	}))
	t.Cleanup(prom.Close)

	queryHTTP := freeTCPPort(t)
	queryGRPC := freeTCPPort(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := fmt.Sprintf(`
service:
  extensions: [jaeger_storage, jaeger_query]
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [jaeger_storage_exporter]
  telemetry:
    metrics:
      level: none
    logs:
      level: error
extensions:
  jaeger_query:
    storage:
      traces: some_storage
      metrics: some_metrics
    http:
      endpoint: 127.0.0.1:%d
    grpc:
      endpoint: 127.0.0.1:%d
  jaeger_storage:
    backends:
      some_storage:
        memory:
          max_traces: 100000
    metric_backends:
      some_metrics:
        prometheus:
          endpoint: %s
          extra_dimensions:
            - name: customer
              display_name: Customer
receivers:
  otlp:
    protocols:
      grpc:
      http:
        endpoint: 127.0.0.1:%d
exporters:
  jaeger_storage_exporter:
    trace_storage: some_storage
    queue:
      enabled: false
`, queryHTTP, queryGRPC, prom.URL, freeTCPPort(t))
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

	resolver := jconfmap.ResolverSettings()
	resolver.URIs = []string{"file:" + cfgPath}
	col, err := otelcol.NewCollector(otelcol.CollectorSettings{
		BuildInfo: component.NewDefaultBuildInfo(),
		Factories: func() (otelcol.Factories, error) { return Components() },
		ConfigProviderSettings: otelcol.ConfigProviderSettings{
			ResolverSettings: resolver,
		},
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- col.Run(t.Context()) }()
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("collector did not shut down in time")
		}
	})
	require.Eventually(t, func() bool { return col.GetState() == otelcol.StateRunning },
		20*time.Second, 50*time.Millisecond, "collector did not reach running state, state=%s", col.GetState())

	queryBase := fmt.Sprintf("http://127.0.0.1:%d", queryHTTP)
	client := &http.Client{Timeout: 5 * time.Second}
	// No Authorization header: the query port's default config has no authenticator.
	search := url.Values{}
	search.Set("service", metricsSearchService)
	search.Set("spanKind", "server")
	search.Set("filter", "customer:"+metricsSearchCustomer)
	search.Set("groupByOperation", "true")
	for _, path := range []string{"/api/metrics/calls", "/api/metrics/latencies", "/api/metrics/errors"} {
		q := url.Values{}
		for k, vs := range search {
			q[k] = append([]string(nil), vs...)
		}
		if path == "/api/metrics/latencies" {
			q.Set("quantile", "0.95")
		}
		status, body := httpGetNoAuth(t, client, queryBase+path+"?"+q.Encode())
		require.Equalf(t, http.StatusOK, status, "metrics API %s rejected an unauthenticated query: %s", path, body)
	}

	traceQuery := url.Values{}
	traceQuery.Set("query.serviceName", "jaeger")
	traceQuery.Set("query.startTimeMin", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	traceQuery.Set("query.startTimeMax", time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
	traceQuery.Set("query.searchDepth", "100")
	tracesURL := queryBase + "/api/v3/traces?" + traceQuery.Encode()

	// The process tracer batches spans for a few seconds before they are
	// written to the memory store. Stop early once the search shows up so the
	// failure is the disclosure itself. After a fix, the whole window elapses
	// and the stored traces still must not contain the search.
	var lastBody string
	deadline := time.Now().Add(12 * time.Second)
	for {
		_, lastBody = httpGetNoAuth(t, client, tracesURL)
		if strings.Contains(lastBody, metricsSearchService) || strings.Contains(lastBody, metricsSearchCustomer) {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if strings.Contains(lastBody, metricsSearchService) {
		t.Fatal("stored traces contain the service name from another caller's metrics search")
	}
	if strings.Contains(lastBody, metricsSearchCustomer) {
		t.Fatal("stored traces contain the customer filter from another caller's metrics search")
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func httpGetNoAuth(t *testing.T, client *http.Client, rawURL string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}
