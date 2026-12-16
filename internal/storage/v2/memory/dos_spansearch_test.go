// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// These tests are the spec for the in-memory search denial of service.
// They fail while a page-sized span search or a paginated trace-id search
// walks every stored span, retains a match record for every one of them, and
// sorts that list before applying the page size. FindSpans and
// findTraceAndIdsPage hold the tenant read lock for that whole call, so the
// time they take is how long writers on the tenant stall.
//
// A fix passes the tests by doing one of the following before that work:
//   - keeping the scan, the retained matches, and the call time bounded by the
//     page rather than by the number of stored spans, including when the
//     caller continues from a page token
//   - refusing the search, without doing that work, when the time window
//     covers the stored spans
//
// The same two store methods are what the query HTTP and gRPC handlers reach
// (GET /api/v3/spans, QueryService.FindSpans, and the v3 trace-summary
// fallback) and what the remote-storage TraceReader handlers call directly.

const (
	dosSmallSpans = 400
	dosLargeSpans = 16000 // 40x dosSmallSpans
)

var (
	dosWindowMin = time.Unix(0, 0).UTC()
	dosWindowMax = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
)

type searchCost struct {
	allocs   float64
	heap     uint64
	elapsed  time.Duration
	returned int
	token    tracestore.PageToken
	err      error
}

func newSpanStore(t *testing.T, spans int) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: uint32(spans + 8)})
	require.NoError(t, err)

	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	base := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= spans; i++ {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(id16(uint64(i)))
		span.SetSpanID(id8(uint64(i)))
		span.SetName("GET /")
		start := base.Add(time.Duration(i) * time.Millisecond)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}
	require.NoError(t, store.WriteTraces(context.Background(), traces))
	return store
}

func id16(v uint64) pcommon.TraceID {
	var id pcommon.TraceID
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = byte(v)
		v >>= 8
	}
	return id
}

func id8(v uint64) pcommon.SpanID {
	var id pcommon.SpanID
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = byte(v)
		v >>= 8
	}
	return id
}

func spanSearchQuery(page uint32, token tracestore.PageToken) tracestore.SpanQueryParams {
	return tracestore.SpanQueryParams{
		StartTimeMin: dosWindowMin,
		StartTimeMax: dosWindowMax,
		Pagination: tracestore.Pagination{
			PageSize:  page,
			PageToken: token,
		},
	}
}

func traceSearchQuery(page uint32, token tracestore.PageToken) tracestore.TraceQueryParams {
	return tracestore.TraceQueryParams{
		Attributes:   pcommon.NewMap(),
		StartTimeMin: dosWindowMin,
		StartTimeMax: dosWindowMax,
		Pagination: &tracestore.Pagination{
			PageSize:  page,
			PageToken: token,
		},
	}
}

// profile runs search once for allocation counts and once, with GC held off,
// for the heap retained by the call and the time the call blocks the caller.
func profile(t *testing.T, search func() (returned int, token tracestore.PageToken, err error)) searchCost {
	t.Helper()
	var cost searchCost
	cost.allocs = testing.AllocsPerRun(1, func() {
		cost.returned, cost.token, cost.err = search()
	})

	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	cost.returned, cost.token, cost.err = search()
	cost.elapsed = time.Since(start)
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc {
		cost.heap = after.HeapAlloc - before.HeapAlloc
	}
	return cost
}

func profileFindSpans(t *testing.T, store *Store, page uint32, token tracestore.PageToken) searchCost {
	t.Helper()
	query := spanSearchQuery(page, token)
	return profile(t, func() (int, tracestore.PageToken, error) {
		var returned int
		var next tracestore.PageToken
		var callErr error
		for chunk, err := range store.FindSpans(context.Background(), query) {
			returned = chunk.Results.SpanCount()
			next = chunk.NextPageToken
			callErr = err
		}
		return returned, next, callErr
	})
}

func profileFindTraceIDs(t *testing.T, store *Store, page uint32, token tracestore.PageToken) searchCost {
	t.Helper()
	query := traceSearchQuery(page, token)
	return profile(t, func() (int, tracestore.PageToken, error) {
		var returned int
		var next tracestore.PageToken
		var callErr error
		for chunk, err := range store.FindTraceIDs(context.Background(), query) {
			returned = len(chunk.Results)
			next = chunk.NextPageToken
			callErr = err
		}
		return returned, next, callErr
	})
}

func assertSearchBounded(t *testing.T, what string, page int, small, large searchCost) {
	t.Helper()
	t.Logf("%s page=%d small allocs=%.0f heap=%d elapsed=%s returned=%d err=%v",
		what, page, small.allocs, small.heap, small.elapsed, small.returned, small.err)
	t.Logf("%s page=%d large allocs=%.0f heap=%d elapsed=%s returned=%d err=%v",
		what, page, large.allocs, large.heap, large.elapsed, large.returned, large.err)

	require.Lessf(t, large.allocs, small.allocs*8+4000,
		"%s page %d allocated %.0f objects on %d spans after %.0f on %d; "+
			"building and sorting a match record per stored span is the denial of service",
		what, page, large.allocs, dosLargeSpans, small.allocs, dosSmallSpans)
	require.Lessf(t, large.heap, small.heap*8+400_000,
		"%s page %d retained %d heap bytes on %d spans after %d on %d; "+
			"the match list must not grow with the store",
		what, page, large.heap, dosLargeSpans, small.heap, dosSmallSpans)

	base := small.elapsed
	if base < 200*time.Microsecond {
		base = 200 * time.Microsecond
	}
	require.Lessf(t, large.elapsed, base*10,
		"%s page %d took %s on %d spans after %s on %d. "+
			"This call holds the tenant read lock until it returns, so writers on that store stall for the same time",
		what, page, large.elapsed, dosLargeSpans, small.elapsed, dosSmallSpans)

	if large.err == nil {
		require.LessOrEqualf(t, large.returned, page,
			"%s returned %d results for a page of %d", what, large.returned, page)
	}
}

func TestFindSpans_PageDoesNotMaterializeEveryStoredSpan(t *testing.T) {
	for _, page := range []uint32{1, 100} {
		t.Run(fmt.Sprintf("page_%d", page), func(t *testing.T) {
			smallStore := newSpanStore(t, dosSmallSpans)
			largeStore := newSpanStore(t, dosLargeSpans)
			small := profileFindSpans(t, smallStore, page, "")
			large := profileFindSpans(t, largeStore, page, "")
			assertSearchBounded(t, "FindSpans", int(page), small, large)

			// A continuation token must not be an excuse to scan the store again.
			if large.token == "" {
				return
			}
			smallCont := small
			if small.token != "" {
				smallCont = profileFindSpans(t, smallStore, page, small.token)
			}
			largeCont := profileFindSpans(t, largeStore, page, large.token)
			assertSearchBounded(t, "FindSpans continuation", int(page), smallCont, largeCont)
		})
	}
}

func TestFindTraceIDs_PageDoesNotMaterializeEveryStoredTrace(t *testing.T) {
	for _, page := range []uint32{1, 100} {
		t.Run(fmt.Sprintf("page_%d", page), func(t *testing.T) {
			smallStore := newSpanStore(t, dosSmallSpans)
			largeStore := newSpanStore(t, dosLargeSpans)
			small := profileFindTraceIDs(t, smallStore, page, "")
			large := profileFindTraceIDs(t, largeStore, page, "")
			assertSearchBounded(t, "FindTraceIDs", int(page), small, large)

			if large.token == "" {
				return
			}
			smallCont := small
			if small.token != "" {
				smallCont = profileFindTraceIDs(t, smallStore, page, small.token)
			}
			largeCont := profileFindTraceIDs(t, largeStore, page, large.token)
			assertSearchBounded(t, "FindTraceIDs continuation", int(page), smallCont, largeCont)
		})
	}
}
