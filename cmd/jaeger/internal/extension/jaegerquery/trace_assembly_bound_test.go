// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// maxSpansAShippedTraceResponseMayRetain is the most spans the configuration a
// process starts with may keep for one trace. Zero means unlimited. A value
// above this ceiling is unlimited for a single request in practice.
const maxSpansAShippedTraceResponseMayRetain = 50_000

// TestBoundedTraceAssemblyShippedConfig drives the stock query configuration
// through the memory store used by all-in-one and the HTTP routes that assemble
// a trace. The storage exporter's sanitizers run on each write. The response
// must stay within the shipped max_trace_size, which itself must be a positive
// bound. The test fails while that default is zero.
func TestBoundedTraceAssemblyShippedConfig(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	require.Positive(t, cfg.MaxTraceSize)
	require.LessOrEqual(t, cfg.MaxTraceSize, maxSpansAShippedTraceResponseMayRetain)

	const extra = 8
	written := cfg.MaxTraceSize + extra
	store := writeSanitizedTrace(t, written)
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{
		MaxTraceSize: cfg.MaxTraceSize,
	})
	gw := &apiv3.HTTPGateway{
		QueryService: qs,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)

	traceURL := "/api/v3/traces/" + v1adapter.ToV1TraceID(shippedTraceID).String()
	for _, raw := range []bool{false, true} {
		name := "aggregated"
		target := traceURL
		if raw {
			name = "raw traces"
			target += "?rawTraces=true"
		}
		t.Run("get "+name, func(t *testing.T) {
			status, spans := httpSpans(t, mux, target)
			require.Equal(t, http.StatusOK, status)
			require.Positive(t, spans)
			require.LessOrEqual(t, spans, cfg.MaxTraceSize)
		})
	}

	q := url.Values{}
	q.Set("query.serviceName", "frontend")
	q.Set("query.startTimeMin", shippedWindowMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", shippedWindowMax.Format(time.RFC3339Nano))
	// The memory store rejects a search depth above its max_traces. One trace is enough.
	q.Set("query.searchDepth", "1")
	t.Run("find traces", func(t *testing.T) {
		status, spans := httpSpans(t, mux, "/api/v3/traces?"+q.Encode())
		require.Equal(t, http.StatusOK, status)
		require.Positive(t, spans)
		require.LessOrEqual(t, spans, cfg.MaxTraceSize)
	})
	t.Run("find trace summaries", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v3/trace-summaries?"+q.Encode(), http.NoBody)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp api_v3.FindTraceSummariesResponse
		require.NoError(t, jsonpb.Unmarshal(rec.Body, &resp))
		require.NotEmpty(t, resp.Summaries)
		for _, summary := range resp.Summaries {
			require.Positive(t, summary.GetSpanCount())
			require.LessOrEqual(t, int(summary.GetSpanCount()), cfg.MaxTraceSize)
		}
	})

	// The writes themselves are what an unbounded exporter accepts. Direct
	// GetTraces must still be able to see more spans than the response cap,
	// otherwise the query bound was never exercised.
	var stored int
	for traces, err := range store.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: shippedTraceID}) {
		require.NoError(t, err)
		for _, td := range traces {
			stored += td.SpanCount()
		}
	}
	require.Equal(t, written, stored)
	require.Greater(t, stored, cfg.MaxTraceSize)
}

// TestBoundedTraceAssemblyMemoryBackendExplicitCap is the same HTTP path with
// a small cap, so a single stored chunk that is larger than the cap cannot be
// returned whole. raw_traces and the summary fallback share that chunk.
func TestBoundedTraceAssemblyMemoryBackendExplicitCap(t *testing.T) {
	const capN = 4
	const written = 20
	store := writeSanitizedTrace(t, written)
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{MaxTraceSize: capN})
	gw := &apiv3.HTTPGateway{
		QueryService: qs,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	traceURL := "/api/v3/traces/" + v1adapter.ToV1TraceID(shippedTraceID).String()

	for _, tc := range []struct {
		name   string
		target string
	}{
		{name: "aggregated", target: traceURL},
		{name: "raw traces", target: traceURL + "?rawTraces=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, spans := httpSpans(t, mux, tc.target)
			require.Equal(t, http.StatusOK, status)
			require.Positive(t, spans)
			require.LessOrEqual(t, spans, capN)
		})
	}

	q := url.Values{}
	q.Set("query.serviceName", "frontend")
	q.Set("query.startTimeMin", shippedWindowMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", shippedWindowMax.Format(time.RFC3339Nano))
	q.Set("query.searchDepth", "1")
	t.Run("find raw traces", func(t *testing.T) {
		status, spans := httpSpans(t, mux, "/api/v3/traces?"+q.Encode()+"&query.rawTraces=true")
		require.Equal(t, http.StatusOK, status)
		require.Positive(t, spans)
		require.LessOrEqual(t, spans, capN)
	})
	t.Run("summaries", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v3/trace-summaries?"+q.Encode(), http.NoBody)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp api_v3.FindTraceSummariesResponse
		require.NoError(t, jsonpb.Unmarshal(rec.Body, &resp))
		require.Len(t, resp.Summaries, 1)
		require.LessOrEqual(t, int(resp.Summaries[0].GetSpanCount()), capN)
		require.Positive(t, resp.Summaries[0].GetSpanCount())
	})
}

func writeSanitizedTrace(t *testing.T, spans int) *memory.Store {
	t.Helper()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: 10})
	require.NoError(t, err)
	for i := 0; i < spans; i++ {
		td := ptrace.NewTraces()
		rs := td.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", "frontend")
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(shippedTraceID)
		var sid [8]byte
		binary.BigEndian.PutUint64(sid[:], uint64(i+1))
		span.SetSpanID(sid)
		span.SetName("op")
		span.SetStartTimestamp(shippedStart)
		span.SetEndTimestamp(shippedStart + pcommon.Timestamp(time.Millisecond))
		require.NoError(t, store.WriteTraces(context.Background(), sanitizer.Sanitize(td)))
	}
	return store
}

func httpSpans(t *testing.T, mux *http.ServeMux, target string) (int, int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var wrapper api_v3.GRPCGatewayWrapper
	if err := jsonpb.Unmarshal(rec.Body, &wrapper); err != nil || wrapper.Result == nil {
		return rec.Code, 0
	}
	return rec.Code, wrapper.Result.ToTraces().SpanCount()
}

var (
	shippedTraceID   = pcommon.TraceID{15: 7}
	shippedWindowMin = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	shippedWindowMax = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	shippedStart     = pcommon.NewTimestampFromTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
)
