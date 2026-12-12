// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// expandingRepeat is accepted by RE2 parsing and by filter validation. The
// memory store then compiles it with regexp.Compile, which unrolls the
// repetition into a program tens of megabytes larger than these 110 bytes.
func expandingRepeat() string {
	return "(?:" + strings.Repeat("a", 100) + "){1000}"
}

// slowMatchRepeat matches by scanning the whole value. On a long span name
// that scan takes well over the budget below while findTraceAndIds,
// findTraceAndIdsPage, and findSpans hold the tenant read lock, so a writer
// stalls for the whole match.
func slowMatchRepeat() string {
	return "(?:a?){1,1000}b"
}

func nestedNameRegex(pattern string) *expression.Call {
	var b builder.Predicate
	return b.And(b.Span().Name.Exists(), b.Span().Name.Matches(pattern))
}

const regexRefusalBudget = 4 << 20

func requireSearchRefused(t *testing.T, err error, elapsed time.Duration, alloc uint64) {
	t.Helper()
	if err == nil || !errors.Is(err, tracestore.ErrFilterInvalid) || alloc > regexRefusalBudget || elapsed > 200*time.Millisecond {
		t.Fatalf("search must refuse the regex as an invalid filter before compiling it: err=%v alloc=%d elapsed=%s", err, alloc, elapsed)
	}
}

func measure(fn func() error) (err error, elapsed time.Duration, alloc uint64) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	err = fn()
	elapsed = time.Since(start)
	runtime.ReadMemStats(&after)
	return err, elapsed, after.TotalAlloc - before.TotalAlloc
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 8}, tenancy.Options{})
	require.NoError(t, err)
	return store
}

func spanTrace(id byte, name string) ptrace.Traces {
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{id})
	span.SetSpanID(pcommon.SpanID{1})
	span.SetName(name)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Unix(1_700_000_000, 0).UTC()))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Unix(1_700_000_001, 0).UTC()))
	return td
}

func TestMemorySearch_RejectsExpandingRegexp(t *testing.T) {
	ctx := context.Background()
	filter := nestedNameRegex(expandingRepeat())

	t.Run("FindTraces", func(t *testing.T) {
		store := newTestStore(t)
		err, elapsed, alloc := measure(func() error {
			for _, err := range store.FindTraces(ctx, tracestore.TraceQueryParams{
				SearchDepth: 1,
				Filter:      filter,
			}) {
				return err
			}
			return nil
		})
		requireSearchRefused(t, err, elapsed, alloc)
	})

	t.Run("FindTraceIDs", func(t *testing.T) {
		store := newTestStore(t)
		err, elapsed, alloc := measure(func() error {
			for _, err := range store.FindTraceIDs(ctx, tracestore.TraceQueryParams{
				SearchDepth: 1,
				Filter:      filter,
			}) {
				return err
			}
			return nil
		})
		requireSearchRefused(t, err, elapsed, alloc)
	})

	t.Run("FindTraceIDs paginated", func(t *testing.T) {
		store := newTestStore(t)
		err, elapsed, alloc := measure(func() error {
			for _, err := range store.FindTraceIDs(ctx, tracestore.TraceQueryParams{
				Filter:     filter,
				Pagination: &tracestore.Pagination{PageSize: 1},
			}) {
				return err
			}
			return nil
		})
		requireSearchRefused(t, err, elapsed, alloc)
	})

	t.Run("FindSpans", func(t *testing.T) {
		store := newTestStore(t)
		err, elapsed, alloc := measure(func() error {
			for _, err := range store.FindSpans(ctx, tracestore.SpanQueryParams{Filter: filter}) {
				return err
			}
			return nil
		})
		requireSearchRefused(t, err, elapsed, alloc)
	})
}

func TestMemorySearch_AcceptsOrdinaryRegexp(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	require.NoError(t, store.WriteTraces(ctx, spanTrace(1, "GET /api/v1/cart")))
	filter := nestedNameRegex(`^GET /api/v[0-9]+/.*$`)

	var traces int
	for batch, err := range store.FindTraces(ctx, tracestore.TraceQueryParams{SearchDepth: 1, Filter: filter}) {
		require.NoError(t, err)
		traces += len(batch)
	}
	require.Equal(t, 1, traces)

	var ids int
	for chunk, err := range store.FindTraceIDs(ctx, tracestore.TraceQueryParams{SearchDepth: 1, Filter: filter}) {
		require.NoError(t, err)
		ids += len(chunk.Results)
	}
	require.Equal(t, 1, ids)

	var spans int
	for chunk, err := range store.FindSpans(ctx, tracestore.SpanQueryParams{Filter: filter}) {
		require.NoError(t, err)
		spans += chunk.Results.SpanCount()
	}
	require.Equal(t, 1, spans)
}

// TestMemorySearch_DoesNotBlockWritersOnSlowRegexp pins that a match does not
// run while the tenant lock is held. The pattern is a small, portable RE2
// expression; the cost is the scan of a long stored span name, not compilation.
func TestMemorySearch_DoesNotBlockWritersOnSlowRegexp(t *testing.T) {
	const blockBudget = 100 * time.Millisecond
	haystack := strings.Repeat("a", 20000)
	filter := nestedNameRegex(slowMatchRepeat())

	searches := []struct {
		name string
		run  func(*Store) error
	}{
		{
			name: "FindTraces",
			run: func(store *Store) error {
				for _, err := range store.FindTraces(context.Background(), tracestore.TraceQueryParams{
					SearchDepth: 1,
					Filter:      filter,
				}) {
					return err
				}
				return nil
			},
		},
		{
			name: "FindTraceIDs",
			run: func(store *Store) error {
				for _, err := range store.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
					Filter:     filter,
					Pagination: &tracestore.Pagination{PageSize: 1},
				}) {
					return err
				}
				return nil
			},
		},
		{
			name: "FindSpans",
			run: func(store *Store) error {
				for _, err := range store.FindSpans(context.Background(), tracestore.SpanQueryParams{Filter: filter}) {
					return err
				}
				return nil
			},
		},
	}

	for _, search := range searches {
		t.Run(search.name, func(t *testing.T) {
			store := newTestStore(t)
			require.NoError(t, store.WriteTraces(context.Background(), spanTrace(1, haystack)))

			// The writer starts after compilation and waits out the match, so it
			// overlaps the tenant lock instead of evicting the long span first.
			var maxWait atomic.Int64
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				timer := time.NewTimer(20 * time.Millisecond)
				select {
				case <-stop:
					timer.Stop()
					return
				case <-timer.C:
				}
				var n byte = 2
				for {
					select {
					case <-stop:
						return
					default:
					}
					n++
					start := time.Now()
					err := store.WriteTraces(context.Background(), spanTrace(n, "ping"))
					waited := time.Since(start).Nanoseconds()
					for {
						old := maxWait.Load()
						if waited <= old || maxWait.CompareAndSwap(old, waited) {
							break
						}
					}
					if err != nil {
						return
					}
				}
			}()

			start := time.Now()
			err := search.run(store)
			elapsed := time.Since(start)
			close(stop)
			wg.Wait()

			waited := time.Duration(maxWait.Load())
			if waited >= blockBudget || elapsed >= 200*time.Millisecond {
				t.Fatalf("slow regex match stalled the store: err=%v elapsed=%s writerWait=%s", err, elapsed, waited)
			}
			if err != nil {
				require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
			}
		})
	}
}
