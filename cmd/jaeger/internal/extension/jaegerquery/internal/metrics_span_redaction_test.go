// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRedactMetricsSearchOnSpan(t *testing.T) {
	tests := []struct {
		name      string
		basePath  string
		method    string
		target    string
		wantQuery string
	}{
		{
			name:      "metrics search",
			target:    "/api/metrics/calls?service=search-service&filter=customer:search-customer&spanKind=server",
			wantQuery: "filter=REDACTED&service=REDACTED&spanKind=REDACTED",
		},
		{
			name:      "metrics search rejected before the reader runs",
			target:    "/api/metrics/latencies?service=search-service",
			wantQuery: "service=REDACTED",
		},
		{
			name:      "metrics path the mux redirects",
			target:    "/api//metrics/./calls?service=search-service",
			wantQuery: "service=REDACTED",
		},
		{
			name:      "metrics path with a method the mux rejects",
			method:    http.MethodPost,
			target:    "/api/metrics/errors?service=search-service",
			wantQuery: "service=REDACTED",
		},
		{
			name:      "metrics search under a base path",
			basePath:  "/jaeger",
			target:    "/jaeger/api/metrics/calls?service=search-service",
			wantQuery: "service=REDACTED",
		},
		{
			name:      "metrics prefix of a base path is not enough",
			basePath:  "/jaeger",
			target:    "/api/metrics/calls?service=other-service",
			wantQuery: "service=other-service",
		},
		{
			name:      "other routes keep the query",
			target:    "/api/dependencies?endTs=1&lookback=2",
			wantQuery: "endTs=1&lookback=2",
		},
		{
			name:      "path that only starts like the metrics route",
			target:    "/api/metricsfoo?service=other-service",
			wantQuery: "service=other-service",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			tp := tracesdk.NewTracerProvider(
				tracesdk.WithSyncer(exporter),
				tracesdk.WithSampler(tracesdk.AlwaysSample()),
			)
			t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

			aH := NewAPIHandler(nil, HandlerOptions.BasePath(tt.basePath))
			handler := otelhttp.NewHandler(
				aH.redactMetricsSearchOnSpan(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				})),
				"test",
				otelhttp.WithTracerProvider(tp),
			)
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, tt.target, http.NoBody))

			spans := exporter.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantQuery, attributeValue(t, spans[0].Attributes, "url.query"))
		})
	}
}

func TestRedactMetricsSearchOnSpanWithoutQuery(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := tracesdk.NewTracerProvider(
		tracesdk.WithSyncer(exporter),
		tracesdk.WithSampler(tracesdk.AlwaysSample()),
	)
	t.Cleanup(func() { require.NoError(t, tp.Shutdown(context.Background())) })

	aH := NewAPIHandler(nil)
	handler := otelhttp.NewHandler(
		aH.redactMetricsSearchOnSpan(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})),
		"test",
		otelhttp.WithTracerProvider(tp),
	)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/metrics/dimensions", http.NoBody))

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	for _, a := range spans[0].Attributes {
		assert.NotEqual(t, "url.query", string(a.Key))
	}
}
