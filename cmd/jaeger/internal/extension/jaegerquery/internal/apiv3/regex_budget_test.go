// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// expandingRepeat is a short RE2 pattern a client can put in query.filter.
// The memory store compiles it into a program tens of megabytes larger than
// the text. The HTTP search must refuse it before that allocation.
func expandingRepeat() string {
	return "(?:" + strings.Repeat("a", 100) + "){1000}"
}

func regexFilterJSON(pattern string) string {
	return `{"op":"and","args":[` +
		`{"call":{"op":"exists","args":[{"field":{"name":"name","level":"span"}}]}},` +
		`{"call":{"op":"regex","args":[{"field":{"name":"name","level":"span"}},{"scalar":{"value":"` + pattern + `","type":"string"}}]}}]}`
}

func searchURL(path, pattern string, pageSize bool) string {
	q := url.Values{}
	now := time.Now().UTC()
	q.Set(paramTimeMin, now.Add(-time.Hour).Format(time.RFC3339Nano))
	q.Set(paramTimeMax, now.Format(time.RFC3339Nano))
	q.Set(paramFilter, regexFilterJSON(pattern))
	if pageSize {
		q.Set(paramPageSize, "1")
	}
	return path + "?" + q.Encode()
}

func memoryGateway(t *testing.T) http.Handler {
	t.Helper()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: 4}, tenancy.Options{})
	require.NoError(t, err)
	var deps depstore.Reader
	qs := querysvc.NewQueryService(store, deps, querysvc.QueryServiceOptions{})
	gw := &HTTPGateway{
		QueryService: qs,
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	return mux
}

func TestHTTPSearch_RejectsExpandingRegexp(t *testing.T) {
	mux := memoryGateway(t)
	// Trace search, span search, and a paginated summary search (the summary
	// path reads trace IDs from the memory store).
	cases := []struct {
		name string
		url  string
	}{
		{name: "traces", url: searchURL(routeFindTraces, expandingRepeat(), false)},
		{name: "spans", url: searchURL(routeFindSpans, expandingRepeat(), false)},
		{name: "trace summaries", url: searchURL(routeFindSummaries, expandingRepeat(), true)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			rec := httptest.NewRecorder()
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			start := time.Now()
			mux.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			alloc := after.TotalAlloc - before.TotalAlloc
			if rec.Code != http.StatusBadRequest || alloc > 4<<20 || elapsed > 200*time.Millisecond {
				t.Fatalf("GET %s must refuse the regex before the store compiles it: status=%d body=%s alloc=%d elapsed=%s",
					tc.name, rec.Code, rec.Body.String(), alloc, elapsed)
			}
		})
	}
}

func TestHTTPSearch_AcceptsOrdinaryRegexp(t *testing.T) {
	mux := memoryGateway(t)
	req := httptest.NewRequest(http.MethodGet, searchURL(routeFindTraces, `^GET /api/.*$`, false), nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotEqual(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
}
