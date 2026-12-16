// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

// storedTraces is large enough that retaining one id per index key dwarfs a
// search that stops after the requested number of traces.
const storedTraces = 4000

// TestFindTraceIDsDoesNotMaterializeTheWholeWindow fails while a Badger trace
// search copies every matching index key into a slice and only then applies
// NumTraces. A search whose window holds every stored trace must cost about the
// same as a search whose window holds only the number of traces asked for.
func TestFindTraceIDsDoesNotMaterializeTheWholeWindow(t *testing.T) {
	db := openScanDB(t)
	cache := NewCacheStore(db, time.Hour)
	writer := NewSpanWriter(db, cache, time.Hour)
	reader := NewTraceReader(db, cache, true)

	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIndexedSpans(t, writer, "checkout", "get-order", storedTraces, start)
	newest := start.Add(time.Duration(storedTraces-1) * time.Millisecond)

	// A service search whose window holds one trace is the cost of stopping at
	// the limit. The primary-key scan cannot use its own narrow window as that
	// control: it copies every span key it walks, and a short window still
	// walks the whole table before the limit is applied.
	baselineMin, baselineMax := narrowBounds(newest, 1)
	baselineQuery := serviceQuery(1, baselineMin, baselineMax)
	_, err := reader.FindTraceIDs(t.Context(), &baselineQuery)
	require.NoError(t, err)
	baselineN, baselineAlloc := measureFindTraceIDs(t, reader, baselineQuery)
	require.Equal(t, 1, baselineN)

	cases := []struct {
		name     string
		limit    uint32
		query    func(limit uint32, min, max time.Time) spanstore.TraceQueryParameters
		baseline bool
	}{
		{name: "service", limit: 1, query: serviceQuery},
		{name: "service", limit: 5, query: serviceQuery},
		{name: "operation", limit: 1, query: operationQuery},
		{name: "tag", limit: 1, query: tagQuery},
		{name: "operation and tag", limit: 1, query: operationAndTagQuery},
		{name: "duration", limit: 1, query: durationQuery},
		{name: "duration", limit: 5, query: durationQuery},
		// No service name: FindTraceIDs scans primary keys. The query service
		// refuses that shape; the reader still applies the limit only after
		// the scan. See baseline above for why the control is a one-trace index seek.
		{name: "time range", limit: 1, query: timeRangeQuery, baseline: true},
		{name: "time range", limit: 5, query: timeRangeQuery, baseline: true},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%d", tc.name, tc.limit), func(t *testing.T) {
			wideMin, wideMax := start.Add(-time.Second), newest.Add(time.Second)
			narrowMin, narrowMax := narrowBounds(newest, int(tc.limit))
			wide := tc.query(tc.limit, wideMin, wideMax)
			narrow := tc.query(tc.limit, narrowMin, narrowMax)

			// Prime caches so the measured calls are the search itself.
			_, err := reader.FindTraceIDs(t.Context(), &wide)
			require.NoError(t, err)
			_, err = reader.FindTraceIDs(t.Context(), &narrow)
			require.NoError(t, err)

			wideN, wideAlloc := measureFindTraceIDs(t, reader, wide)
			narrowN, narrowAlloc := measureFindTraceIDs(t, reader, narrow)
			require.Equal(t, int(tc.limit), wideN)
			require.Equal(t, int(tc.limit), narrowN)
			control := narrowAlloc
			if tc.baseline {
				control = baselineAlloc
			}
			assertAllocBoundedByLimit(t, control, wideAlloc)
		})
	}
}

func serviceQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	return spanstore.TraceQueryParameters{
		ServiceName:  "checkout",
		NumTraces:    limit,
		StartTimeMin: min,
		StartTimeMax: max,
	}
}

func operationQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	q := serviceQuery(limit, min, max)
	q.OperationName = "get-order"
	return q
}

func tagQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	q := serviceQuery(limit, min, max)
	q.Tags = map[string]string{"http.status_code": "200"}
	return q
}

func operationAndTagQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	q := operationQuery(limit, min, max)
	q.Tags = map[string]string{"http.status_code": "200"}
	return q
}

func durationQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	q := serviceQuery(limit, min, max)
	q.DurationMin = time.Millisecond
	q.DurationMax = 2 * time.Millisecond
	return q
}

func timeRangeQuery(limit uint32, min, max time.Time) spanstore.TraceQueryParameters {
	return spanstore.TraceQueryParameters{
		NumTraces:    limit,
		StartTimeMin: min,
		StartTimeMax: max,
	}
}

// narrowBounds covers the limit newest spans. Spans are written 1ms apart.
func narrowBounds(newest time.Time, limit int) (time.Time, time.Time) {
	return newest.Add(-time.Duration(limit-1)*time.Millisecond - 100*time.Microsecond),
		newest.Add(100 * time.Microsecond)
}

func openScanDB(t *testing.T) *badger.DB {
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
	return db
}

func writeIndexedSpans(t *testing.T, writer *SpanWriter, service, operation string, count int, start time.Time) {
	t.Helper()
	for i := range count {
		span := model.Span{
			TraceID:       model.TraceID{High: 1, Low: uint64(i + 1)},
			SpanID:        model.SpanID(i + 1),
			OperationName: operation,
			Process: &model.Process{
				ServiceName: service,
			},
			StartTime: start.Add(time.Duration(i) * time.Millisecond),
			Duration:  time.Millisecond,
			Tags: []model.KeyValue{
				{Key: "http.status_code", VType: model.StringType, VStr: "200"},
			},
		}
		require.NoError(t, writer.WriteSpan(t.Context(), &span))
	}
}

func measureFindTraceIDs(t *testing.T, reader *TraceReader, query spanstore.TraceQueryParameters) (int, uint64) {
	t.Helper()
	const samples = 5
	allocs := make([]uint64, samples)
	var n int
	for i := range allocs {
		var ids []model.TraceID
		var err error
		allocs[i] = allocatedBytes(func() {
			ids, err = reader.FindTraceIDs(t.Context(), &query)
		})
		require.NoError(t, err)
		n = len(ids)
	}
	return n, medianAlloc(allocs)
}

// assertAllocBoundedByLimit fails when the wide window retains a copy of every
// matching id. The narrow window already contains only the requested number of
// traces, which is what stopping the iterator at that number costs.
func assertAllocBoundedByLimit(t *testing.T, narrowAlloc, wideAlloc uint64) {
	t.Helper()
	limit := narrowAlloc*3 + 32*1024
	if wideAlloc > limit {
		t.Fatalf("search allocated %d bytes for a window covering every stored trace, versus %d bytes when the window held only the requested traces (bound %d)", wideAlloc, narrowAlloc, limit)
	}
}

func medianAlloc(samples []uint64) uint64 {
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

func allocatedBytes(fn func()) uint64 {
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
