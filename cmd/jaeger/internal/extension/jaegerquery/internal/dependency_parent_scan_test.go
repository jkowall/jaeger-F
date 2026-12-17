// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// maxScanGrowth matches the memory-store test: 4x the spans may take up to 8x
// as long. A quadratic parent scan grows by about 16x or more.
const maxScanGrowth = 8.0

// TestHTTPDependenciesWithServiceHopsDisabledStaysLinear is the query API the
// scan runs behind. GET /api/dependencies parses a positive lookback and calls
// QueryService.GetDependencies, which calls the memory store with no span cap.
// gRPC QueryService.GetDependencies (api_v2 and api_v3) and the MCP
// get_service_dependencies tool call that same QueryService method and are not
// timed separately.
func TestHTTPDependenciesWithServiceHopsDisabledStaysLinear(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)

	small := measureHTTPDependencyScan(t, 8_000)
	large := measureHTTPDependencyScan(t, 32_000)

	require.Greater(t, small, time.Duration(0))
	require.Lessf(t,
		float64(large)/float64(small),
		maxScanGrowth,
		"GET /api/dependencies grew from %s at 8000 spans to %s at 32000 spans",
		small, large,
	)
}

func measureHTTPDependencyScan(t *testing.T, childSpans int) time.Duration {
	t.Helper()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: 4})
	require.NoError(t, err)
	when := time.Now().UTC()
	children, parent := httpWideTrace(childSpans, when)
	require.NoError(t, store.WriteTraces(context.Background(), children))
	require.NoError(t, store.WriteTraces(context.Background(), parent))

	queryService := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	handler := NewAPIHandler(queryService)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	end := when.Add(time.Minute)
	url := fmt.Sprintf("%s/api/dependencies?endTs=%d&lookback=%d",
		server.URL, end.UnixMilli(), time.Hour.Milliseconds())
	start := time.Now()
	response, err := server.Client().Get(url)
	elapsed := time.Since(start)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)

	var body struct {
		Data []struct {
			Parent    string `json:"parent"`
			Child     string `json:"child"`
			CallCount uint64 `json:"callCount"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	require.Len(t, body.Data, 1)
	require.Equal(t, "frontend", body.Data[0].Parent)
	require.Equal(t, "checkout", body.Data[0].Child)
	require.Equal(t, uint64(childSpans), body.Data[0].CallCount)
	return elapsed
}

func httpWideTrace(childSpans int, when time.Time) (children, parent ptrace.Traces) {
	traceID := pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}
	var parentID pcommon.SpanID
	binary.BigEndian.PutUint64(parentID[:], uint64(childSpans+1))
	ts := pcommon.NewTimestampFromTime(when)

	children = ptrace.NewTraces()
	childRS := children.ResourceSpans().AppendEmpty()
	childRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "checkout")
	spans := childRS.ScopeSpans().AppendEmpty().Spans()
	spans.EnsureCapacity(childSpans)
	for i := 1; i <= childSpans; i++ {
		var id pcommon.SpanID
		binary.BigEndian.PutUint64(id[:], uint64(i))
		span := spans.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(id)
		span.SetParentSpanID(parentID)
		span.SetName("call")
		span.SetStartTimestamp(ts)
		span.SetEndTimestamp(ts)
	}

	parent = ptrace.NewTraces()
	parentRS := parent.ResourceSpans().AppendEmpty()
	parentRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "frontend")
	parentSpan := parentRS.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	parentSpan.SetTraceID(traceID)
	parentSpan.SetSpanID(parentID)
	parentSpan.SetName("request")
	parentSpan.SetStartTimestamp(ts)
	parentSpan.SetEndTimestamp(ts)
	return children, parent
}
