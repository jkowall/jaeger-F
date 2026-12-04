// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
)

// TestHTTPSpanSearch_WideWindowDoesNotScanTheStore is the request from the
// attack path: an unauthenticated GET of /api/v3/spans, and the paginated
// trace-summary search that shares the scan, against the in-memory store the
// all-in-one binary serves. The window runs from the epoch to year 9999, which
// the parser and the query service accept, and the page size is 1 (or omitted,
// so the query service fills in its default). The reader must not allocate a
// match record per stored span or hold its tenant lock for a full-store sort
// in order to return that page.
//
// The test fails while that scan is still what the handlers run. It passes
// when the request is rejected before the scan, or when the scan itself no
// longer grows with the store. A rejection has to be a 400: a 500 means the
// search still failed after it started.

const (
	httpSmallSpans = 400
	httpLargeSpans = 16000
)

func TestHTTPSpanSearch_WideWindowDoesNotScanTheStore(t *testing.T) {
	windowMin := time.Unix(0, 0).UTC()
	windowMax := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("spans_page_1", func(t *testing.T) {
		assertHTTPSearchBounded(t, "/api/v3/spans", windowMin, windowMax, "1", 1)
	})
	t.Run("spans_default_page", func(t *testing.T) {
		// An omitted page size is still a small page: the query service
		// substitutes DefaultPageSize and the reader must not scan the store.
		assertHTTPSearchBounded(t, "/api/v3/spans", windowMin, windowMax, "", int(querysvc.DefaultPageSize))
	})
	t.Run("trace_summaries_page_1", func(t *testing.T) {
		enablePagination(t)
		assertHTTPSearchBounded(t, "/api/v3/trace-summaries", windowMin, windowMax, "1", 1)
	})
}

func assertHTTPSearchBounded(t *testing.T, path string, windowMin, windowMax time.Time, page string, pageLimit int) {
	t.Helper()
	small := profileHTTPSearch(t, newHTTPSearchStore(t, httpSmallSpans), path, windowMin, windowMax, page)
	large := profileHTTPSearch(t, newHTTPSearchStore(t, httpLargeSpans), path, windowMin, windowMax, page)
	t.Logf("%s small status=%d allocs=%.0f heap=%d elapsed=%s returned=%d",
		path, small.status, small.allocs, small.heap, small.elapsed, small.returned)
	t.Logf("%s large status=%d allocs=%.0f heap=%d elapsed=%s returned=%d",
		path, large.status, large.allocs, large.heap, large.elapsed, large.returned)

	require.Containsf(t, []int{http.StatusOK, http.StatusBadRequest}, large.status,
		"%s status %d: the wide window must be served as one page or refused with 400 before the scan, with no credentials",
		path, large.status)

	require.Lessf(t, large.allocs, small.allocs*8+4000,
		"%s allocated %.0f objects for a page of %d over %d spans after %.0f over %d",
		path, large.allocs, pageLimit, httpLargeSpans, small.allocs, httpSmallSpans)
	require.Lessf(t, large.heap, small.heap*8+400_000,
		"%s retained %d heap bytes over %d spans after %d over %d",
		path, large.heap, httpLargeSpans, small.heap, httpSmallSpans)
	base := small.elapsed
	if base < 200*time.Microsecond {
		base = 200 * time.Microsecond
	}
	require.Lessf(t, large.elapsed, base*10,
		"%s took %s over %d spans after %s over %d; the memory reader holds the tenant read lock for the scan and the sort",
		path, large.elapsed, httpLargeSpans, small.elapsed, httpSmallSpans)
	if large.status == http.StatusOK {
		require.LessOrEqualf(t, large.returned, pageLimit,
			"%s returned %d results for a page bounded by %d", path, large.returned, pageLimit)
	}
}

type httpSearchCost struct {
	status   int
	allocs   float64
	heap     uint64
	elapsed  time.Duration
	returned int
}

func newHTTPSearchStore(t *testing.T, spans int) *memory.Store {
	t.Helper()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: uint32(spans + 8)})
	require.NoError(t, err)
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	base := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= spans; i++ {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(httpID16(uint64(i)))
		span.SetSpanID(httpID8(uint64(i)))
		span.SetName("GET /")
		start := base.Add(time.Duration(i) * time.Millisecond)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}
	require.NoError(t, store.WriteTraces(context.Background(), traces))
	return store
}

func httpID16(v uint64) pcommon.TraceID {
	var id pcommon.TraceID
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = byte(v)
		v >>= 8
	}
	return id
}

func httpID8(v uint64) pcommon.SpanID {
	var id pcommon.SpanID
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = byte(v)
		v >>= 8
	}
	return id
}

func httpSearchHandler(store *memory.Store) http.Handler {
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	gw := &HTTPGateway{
		QueryService: qs,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	return mux
}

func httpSearchRequest(path string, windowMin, windowMax time.Time, page string) *http.Request {
	q := url.Values{}
	q.Set("query.startTimeMin", windowMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", windowMax.Format(time.RFC3339Nano))
	if page != "" {
		q.Set("query.pagination.pageSize", page)
	}
	return httptest.NewRequest(http.MethodGet, path+"?"+q.Encode(), http.NoBody)
}

func profileHTTPSearch(t *testing.T, store *memory.Store, path string, windowMin, windowMax time.Time, page string) httpSearchCost {
	t.Helper()
	handler := httpSearchHandler(store)
	serve := func() (int, int) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httpSearchRequest(path, windowMin, windowMax, page))
		return rec.Code, httpResultCount(t, path, rec.Body.Bytes(), rec.Code)
	}

	var cost httpSearchCost
	cost.allocs = testing.AllocsPerRun(1, func() {
		cost.status, cost.returned = serve()
	})

	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	cost.status, cost.returned = serve()
	cost.elapsed = time.Since(start)
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc {
		cost.heap = after.HeapAlloc - before.HeapAlloc
	}
	return cost
}

func httpResultCount(t *testing.T, path string, body []byte, status int) int {
	t.Helper()
	if status != http.StatusOK {
		return 0
	}
	if path == "/api/v3/spans" {
		var wrapper struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(body, &wrapper); err != nil {
			return 0
		}
		var resp api_v3.FindSpansResponse
		if err := jsonpb.Unmarshal(bytes.NewReader(wrapper.Result), &resp); err != nil || resp.GetSpans() == nil {
			return 0
		}
		return resp.GetSpans().ToTraces().SpanCount()
	}
	var resp api_v3.FindTraceSummariesResponse
	if err := jsonpb.Unmarshal(bytes.NewReader(body), &resp); err != nil {
		return 0
	}
	return len(resp.GetSummaries())
}
