// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"runtime/debug"
	"strconv"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/spanstoremetrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// queryAPIStoredTraces is large enough that copying every matching Badger index
// key dominates a search that keeps only the requested trace.
const queryAPIStoredTraces = 4000

// TestQueryAPIDoesNotMaterializeTheWholeBadgerWindow drives the query API the
// same way a caller does: an HTTP search, and the v3 gRPC search, over a Badger
// store. The requested depth is 1. The window that contains every stored trace
// must not allocate in proportion to that window.
func TestQueryAPIDoesNotMaterializeTheWholeBadgerWindow(t *testing.T) {
	h := newBadgerQueryHarness(t, queryAPIStoredTraces)
	wideMin, wideMax := h.start.Add(-time.Second), h.newest.Add(time.Second)
	narrowMin, narrowMax := h.newest.Add(-100*time.Microsecond), h.newest.Add(100*time.Microsecond)
	centuryMin := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	centuryMax := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		path  string
		extra url.Values
	}{
		{name: "service", path: routeFindTraces},
		{name: "operation", path: routeFindTraces, extra: url.Values{"query.operationName": {"get-order"}}},
		{name: "tag", path: routeFindTraces, extra: url.Values{"query.attributes": {`{"http.status_code":"200"}`}}},
		{
			name:  "operation and tag",
			path:  routeFindTraces,
			extra: url.Values{"query.operationName": {"get-order"}, "query.attributes": {`{"http.status_code":"200"}`}},
		},
		{
			name:  "duration",
			path:  routeFindTraces,
			extra: url.Values{"query.durationMin": {"1ms"}, "query.durationMax": {"2ms"}},
		},
		{name: "summaries", path: routeFindSummaries},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			narrowURL := searchURL(tc.path, 1, narrowMin, narrowMax, tc.extra)
			wideURL := searchURL(tc.path, 1, wideMin, wideMax, tc.extra)
			h.serve(narrowURL)
			h.serve(wideURL)

			narrowCode, narrowAlloc := h.measure(t, narrowURL)
			wideCode, wideAlloc := h.measure(t, wideURL)
			require.Equal(t, http.StatusOK, narrowCode)
			require.Equal(t, http.StatusOK, wideCode)
			assertQueryAllocBounded(t, narrowAlloc, wideAlloc)

			// A century-wide window is accepted today. When it is, it has to
			// stay within the same bound. A fix that rejects the window leaves
			// this check with nothing to measure.
			centuryURL := searchURL(tc.path, 1, centuryMin, centuryMax, tc.extra)
			centuryCode, centuryAlloc := h.measure(t, centuryURL)
			if centuryCode == http.StatusOK {
				assertQueryAllocBounded(t, narrowAlloc, centuryAlloc)
			}
		})
	}

	t.Run("grpc", func(t *testing.T) {
		narrow := h.grpcRequest(narrowMin, narrowMax)
		wide := h.grpcRequest(wideMin, wideMax)
		require.NoError(t, h.collectGRPC(narrow))
		require.NoError(t, h.collectGRPC(wide))

		narrowN, narrowAlloc := h.measureGRPC(t, narrow)
		wideN, wideAlloc := h.measureGRPC(t, wide)
		require.Equal(t, 1, narrowN)
		require.Equal(t, 1, wideN)
		assertQueryAllocBounded(t, narrowAlloc, wideAlloc)

		centuryN, centuryAlloc := h.measureGRPC(t, h.grpcRequest(centuryMin, centuryMax))
		if centuryN == 1 {
			assertQueryAllocBounded(t, narrowAlloc, centuryAlloc)
		}
	})
}

type badgerQueryHarness struct {
	ctx     context.Context
	mux     *http.ServeMux
	handler *Handler
	start   time.Time
	newest  time.Time
}

func newBadgerQueryHarness(t *testing.T, count int) *badgerQueryHarness {
	t.Helper()
	opts := badger.DefaultOptions("").
		WithInMemory(true).
		WithLogger(nil).
		WithSyncWrites(false)
	db, err := badger.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	cache := spanstore.NewCacheStore(db, time.Hour)
	writer := spanstore.NewSpanWriter(db, cache, time.Hour)
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := range count {
		span := model.Span{
			TraceID:       model.TraceID{High: 1, Low: uint64(i + 1)},
			SpanID:        model.SpanID(i + 1),
			OperationName: "get-order",
			Process:       &model.Process{ServiceName: "checkout"},
			StartTime:     start.Add(time.Duration(i) * time.Millisecond),
			Duration:      time.Millisecond,
			Tags: []model.KeyValue{
				{Key: "http.status_code", VType: model.StringType, VStr: "200"},
			},
		}
		require.NoError(t, writer.WriteSpan(t.Context(), &span))
	}

	// Same wrapping the Badger factory uses: metrics decorator, then the v1 adapter.
	reader := spanstore.NewTraceReader(db, cache, true)
	decorated := spanstoremetrics.NewReaderDecorator(reader, metrics.NullFactory)
	querySvc := querysvc.NewQueryService(v1adapter.NewTraceReader(decorated), nil, querysvc.QueryServiceOptions{})

	mux := http.NewServeMux()
	(&HTTPGateway{
		QueryService: querySvc,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}).RegisterRoutes(mux)

	return &badgerQueryHarness{
		ctx:     t.Context(),
		mux:     mux,
		handler: &Handler{QueryService: querySvc},
		start:   start,
		newest:  start.Add(time.Duration(count-1) * time.Millisecond),
	}
}

func searchURL(path string, depth int, min, max time.Time, extra url.Values) string {
	q := url.Values{}
	for key, values := range extra {
		for _, value := range values {
			q.Add(key, value)
		}
	}
	q.Set("query.serviceName", "checkout")
	q.Set("query.searchDepth", strconv.Itoa(depth))
	q.Set("query.startTimeMin", min.UTC().Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", max.UTC().Format(time.RFC3339Nano))
	return path + "?" + q.Encode()
}

func (h *badgerQueryHarness) serve(rawURL string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(h.ctx, http.MethodGet, rawURL, http.NoBody)
	rr := httptest.NewRecorder()
	h.mux.ServeHTTP(rr, req)
	return rr
}

func (h *badgerQueryHarness) measure(t *testing.T, rawURL string) (int, uint64) {
	t.Helper()
	const samples = 5
	allocs := make([]uint64, samples)
	var code int
	for i := range allocs {
		req := httptest.NewRequestWithContext(h.ctx, http.MethodGet, rawURL, http.NoBody)
		rr := httptest.NewRecorder()
		allocs[i] = queryAllocatedBytes(func() {
			h.mux.ServeHTTP(rr, req)
		})
		code = rr.Code
	}
	return code, medianQueryAlloc(allocs)
}

func (h *badgerQueryHarness) grpcRequest(min, max time.Time) *api_v3.FindTracesRequest {
	return &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:  "checkout",
			SearchDepth:  1,
			StartTimeMin: min,
			StartTimeMax: max,
		},
	}
}

func (h *badgerQueryHarness) collectGRPC(req *api_v3.FindTracesRequest) error {
	return h.handler.internalFindTraces(h.ctx, req, func(*jptrace.TracesData) error {
		return nil
	})
}

func (h *badgerQueryHarness) measureGRPC(t *testing.T, req *api_v3.FindTracesRequest) (int, uint64) {
	t.Helper()
	const samples = 5
	allocs := make([]uint64, samples)
	var n int
	var err error
	for i := range allocs {
		allocs[i] = queryAllocatedBytes(func() {
			n = 0
			err = h.handler.internalFindTraces(h.ctx, req, func(*jptrace.TracesData) error {
				n++
				return nil
			})
		})
		require.NoError(t, err)
	}
	return n, medianQueryAlloc(allocs)
}

func assertQueryAllocBounded(t *testing.T, narrowAlloc, wideAlloc uint64) {
	t.Helper()
	limit := narrowAlloc*3 + 32*1024
	if wideAlloc > limit {
		t.Fatalf("search allocated %d bytes for a window covering every stored trace, versus %d bytes when the window held one trace (bound %d)", wideAlloc, narrowAlloc, limit)
	}
}

func medianQueryAlloc(samples []uint64) uint64 {
	got := append([]uint64(nil), samples...)
	for i := 1; i < len(got); i++ {
		v := got[i]
		j := i
		for j > 0 && got[j-1] > v {
			got[j] = got[j-1]
			j--
		}
		got[j] = v
	}
	return got[len(got)/2]
}

func queryAllocatedBytes(fn func()) uint64 {
	previous := debug.SetGCPercent(-1)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	debug.SetGCPercent(previous)
	runtime.GC()
	return after.TotalAlloc - before.TotalAlloc
}
