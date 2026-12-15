// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
)

// queryPairwiseWidth matches the memory-store stall tests. A v3 filter that
// compares an event attribute to itself with greater-than is accepted by the
// query parser and evaluated by the memory store. These requests must come
// back within queryPairwiseBudget, and a span write during the request must
// not wait out the pairwise product.
const (
	queryPairwiseWidth  = 4000
	queryPairwiseBudget = 100 * time.Millisecond
)

// TestPairwiseEventFilterThroughQueryHTTP drives the attack's query entry
// points: GET /api/v3/traces, /api/v3/spans and /api/v3/trace-summaries. The
// gRPC handlers are not called here; they decode a proto filter and then call
// the same QueryService methods these routes call.
func TestPairwiseEventFilterThroughQueryHTTP(t *testing.T) {
	windowStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).Add(-time.Minute)
	windowEnd := windowStart.Add(time.Hour)
	filter := `{"op":"gt","args":[{"attr":{"key":"n","level":"event"}},{"attr":{"key":"n","level":"event"}}]}`

	traces := url.Values{}
	traces.Set(paramTimeMin, windowStart.Format(time.RFC3339Nano))
	traces.Set(paramTimeMax, windowEnd.Format(time.RFC3339Nano))
	traces.Set(paramSearchDepth, "1")
	traces.Set(paramFilter, filter)

	spans := url.Values{}
	spans.Set(paramTimeMin, windowStart.Format(time.RFC3339Nano))
	spans.Set(paramTimeMax, windowEnd.Format(time.RFC3339Nano))
	spans.Set(paramFilter, filter)

	routes := []struct {
		name string
		path string
		raw  string
	}{
		{"traces", routeFindTraces, traces.Encode()},
		{"trace summaries", routeFindSummaries, traces.Encode()},
		{"spans", routeFindSpans, spans.Encode()},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			assertQueryDoesNotStallWriters(t, route.path, route.raw)
		})
	}
}

func assertQueryDoesNotStallWriters(t *testing.T, path, rawQuery string) {
	t.Helper()
	ctx := context.Background()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: 8})
	require.NoError(t, err)
	require.NoError(t, store.WriteTraces(ctx, querySpanWithEvents(1, queryPairwiseWidth)))

	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	router := http.NewServeMux()
	(&HTTPGateway{
		QueryService: qs,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}).RegisterRoutes(router)

	req := httptest.NewRequest(http.MethodGet, path+"?"+rawQuery, http.NoBody)
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	var elapsed time.Duration
	go func() {
		start := time.Now()
		router.ServeHTTP(rr, req)
		elapsed = time.Since(start)
		close(done)
	}()
	defer func() { <-done }()

	// The product holds the tenant read lock for the whole evaluation. Give
	// the handler a moment to take it, then time one ingest.
	time.Sleep(20 * time.Millisecond)
	select {
	case <-done:
	default:
		writeStart := time.Now()
		require.NoError(t, store.WriteTraces(ctx, querySpanWithEvents(2, 0)))
		require.Less(t, time.Since(writeStart), queryPairwiseBudget,
			"WriteTraces blocked for %s during %s", time.Since(writeStart), path)
	}
	<-done
	body := rr.Body.String()
	if strings.Contains(body, "search depth") || strings.Contains(body, "malformed parameter") {
		t.Fatalf("query never reached filter evaluation: %s", body)
	}
	require.Less(t, elapsed, queryPairwiseBudget,
		"%s took %s; the event comparison is still evaluated as a full product", path, elapsed)
}

func querySpanWithEvents(traceByte byte, events int) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "checkout")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	var traceID pcommon.TraceID
	traceID[0] = traceByte
	var spanID pcommon.SpanID
	spanID[0] = traceByte
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName("op")
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	for range events {
		ev := span.Events().AppendEmpty()
		ev.SetName("e")
		ev.SetTimestamp(span.StartTimestamp())
		ev.Attributes().PutInt("n", 1)
	}
	return td
}
