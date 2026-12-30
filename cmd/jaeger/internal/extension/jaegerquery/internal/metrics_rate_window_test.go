// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	promcfg "github.com/jaegertracing/jaeger/internal/config/promcfg"
	promstore "github.com/jaegertracing/jaeger/internal/storage/metricstore/prometheus/metricstore"
	depsmocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// promqlRangeSelector is the `[<duration>]` window inside a PromQL range vector.
// "ms" is listed before "m" so a millisecond unit is not read as minutes.
var promqlRangeSelector = regexp.MustCompile(`\[(\d+(?:\.\d+)?(?:ms|s|m|h|d|w|y))\]`)

// TestMetricsRatePerMillisecondIsNotSentAsMinutes drives the query service the
// way an unauthenticated caller does: GET /api/metrics/{calls,latencies,errors}
// with ratePer in milliseconds. The duration that reaches Prometheus must be
// the duration that was asked for. prometheus/common/model.ParseDuration is the
// parser PromQL uses for that bracket, so a value that parses as minutes here
// is a minutes-long rate window on the backend.
func TestMetricsRatePerMillisecondIsNotSentAsMinutes(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		queries = append(queries, form.Get("query"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
	}))
	t.Cleanup(prom.Close)

	reader, err := promstore.NewMetricsReader(promcfg.Configuration{
		ServerURL:      prom.URL,
		ConnectTimeout: 5 * time.Second,
		LatencyUnit:    "ms",
	}, zap.NewNop(), telemetry.NoopSettings().TracerProvider, nil)
	require.NoError(t, err)

	qs := querysvc.NewQueryService(
		&tracestoremocks.Reader{},
		&depsmocks.Reader{},
		querysvc.QueryServiceOptions{},
	)
	// Default query options leave http.auth unset, which is how the query
	// server ships: metrics routes are mounted with no authenticator.
	opts := DefaultQueryOptions()
	srv, err := createHTTPServer(
		context.Background(),
		qs,
		reader,
		&opts,
		noBackendCaps,
		tenancy.NewManager(&tenancy.Options{}),
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, srv.Close())
	})

	tests := []struct {
		name string
		path string
		want time.Duration
	}{
		{
			name: "calls/999ms",
			path: "/api/metrics/calls?service=any-known-service&ratePer=999",
			want: 999 * time.Millisecond,
		},
		{
			name: "calls/1ms",
			path: "/api/metrics/calls?service=any-known-service&ratePer=1",
			want: time.Millisecond,
		},
		{
			name: "latencies/999ms",
			path: "/api/metrics/latencies?service=any-known-service&quantile=0.95&ratePer=999",
			want: 999 * time.Millisecond,
		},
		{
			name: "errors/999ms",
			path: "/api/metrics/errors?service=any-known-service&ratePer=999",
			want: 999 * time.Millisecond,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			queries = nil
			mu.Unlock()

			req := httptest.NewRequest(http.MethodGet, tc.path, http.NoBody)
			rr := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rr, req)

			require.NotEqual(t, http.StatusUnauthorized, rr.Code, "metrics routes require no credentials")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			mu.Lock()
			got := append([]string(nil), queries...)
			mu.Unlock()
			require.NotEmpty(t, got, "the metrics handler must send the rate query to Prometheus")

			for _, q := range got {
				selectors := promqlRangeSelector.FindAllStringSubmatch(q, -1)
				require.NotEmpty(t, selectors, "query %q has no range selector", q)
				for _, sel := range selectors {
					parsed, err := model.ParseDuration(sel[1])
					require.NoError(t, err, "query %q", q)
					require.Equal(t, tc.want, time.Duration(parsed),
						"rate window in %q must be the requested %s, not a longer unit", q, tc.want)
				}
			}
		})
	}
}
