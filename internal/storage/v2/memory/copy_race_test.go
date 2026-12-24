// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// GetTraces and FindTraces copy a stored trace only after the tenant read lock
// is released, while storeTraces appends to that same trace under the lock.
// The copy must happen while the read lock is still held. These tests fail
// until that is true.
//
// FindSpans already copies under the lock. FindTraceIDs returns ids only.
// GetDependencies walks traces under the lock and does not copy afterward.
// Those paths are not part of this race.

func TestGetTracesCopiesWhileTenantLockHeld(t *testing.T) {
	store := newRaceStore(t)
	traceID := pcommon.TraceID{1}
	otherID := pcommon.TraceID{2}
	require.NoError(t, store.WriteTraces(context.Background(), traceBatch(traceID, 3)))
	require.NoError(t, store.WriteTraces(context.Background(), traceBatch(otherID, 2)))

	copied := installLockHeldMarshal(t, store)
	for traces, err := range store.GetTraces(
		context.Background(),
		tracestore.GetTraceParams{TraceID: traceID},
		tracestore.GetTraceParams{TraceID: otherID},
	) {
		require.NoError(t, err)
		require.NotEmpty(t, traces)
		require.Positive(t, traces[0].SpanCount())
	}
	require.Equal(t, int32(2), copied.Load(), "GetTraces must copy each returned trace")
}

func TestFindTracesCopiesWhileTenantLockHeld(t *testing.T) {
	store := newRaceStore(t)
	traceID := pcommon.TraceID{3}
	require.NoError(t, store.WriteTraces(context.Background(), traceBatch(traceID, 4)))

	copied := installLockHeldMarshal(t, store)
	query := tracestore.TraceQueryParams{
		ServiceName: "race-svc",
		SearchDepth: 10,
		Attributes:  pcommon.NewMap(),
	}
	var yields int
	for traces, err := range store.FindTraces(context.Background(), query) {
		require.NoError(t, err)
		require.NotEmpty(t, traces)
		require.Positive(t, traces[0].SpanCount())
		yields++
	}
	require.Equal(t, 1, yields)
	require.Equal(t, int32(1), copied.Load(), "FindTraces must copy the trace it returns")
}

// TestConcurrentAppendDuringCopyDoesNotFailReaders drives the ingest and query
// paths together. A copy made after the lock is released races the append in
// storeTraces and panics or returns an error; a copy made under the lock does
// neither. A later read, after writers stop, must still return the trace.
func TestConcurrentAppendDuringCopyDoesNotFailReaders(t *testing.T) {
	store := newRaceStore(t)
	ctx := context.Background()
	traceID := pcommon.TraceID{4, 4, 4, 4}
	require.NoError(t, store.WriteTraces(ctx, traceBatch(traceID, 4)))

	var stop atomic.Bool
	var failures atomic.Int64
	var wg sync.WaitGroup
	var once sync.Once
	var first string
	record := func(msg string) {
		failures.Add(1)
		once.Do(func() { first = msg })
	}
	query := tracestore.TraceQueryParams{
		ServiceName: "race-svc",
		SearchDepth: 10,
		Attributes:  pcommon.NewMap(),
	}

	run := func(fn func()) {
		defer wg.Done()
		for !stop.Load() {
			func() {
				defer func() {
					if r := recover(); r != nil {
						record(fmt.Sprintf("panic: %v", r))
					}
				}()
				fn()
			}()
		}
	}

	for range 4 {
		wg.Add(2)
		go run(func() {
			for _, err := range store.GetTraces(ctx, tracestore.GetTraceParams{TraceID: traceID}) {
				if err != nil {
					record("GetTraces: " + err.Error())
				}
			}
		})
		go run(func() {
			for _, err := range store.FindTraces(ctx, query) {
				if err != nil {
					record("FindTraces: " + err.Error())
				}
			}
		})
	}
	for range 4 {
		wg.Add(1)
		go run(func() {
			if err := store.WriteTraces(ctx, traceBatch(traceID, 8)); err != nil {
				record("WriteTraces: " + err.Error())
			}
		})
	}

	time.Sleep(300 * time.Millisecond)
	stop.Store(true)
	wg.Wait()

	var spans int
	for traces, err := range store.GetTraces(ctx, tracestore.GetTraceParams{TraceID: traceID}) {
		require.NoError(t, err)
		require.NotEmpty(t, traces)
		spans += traces[0].SpanCount()
	}
	require.Positive(t, spans, "the trace must still be readable after writers stop")
	require.Zero(t, failures.Load(), "a query panicked or failed while the same trace was being written (%d times); first: %s", failures.Load(), first)
}

func newRaceStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 16})
	require.NoError(t, err)
	return store
}

// installLockHeldMarshal fails the test if cloneTrace's proto marshal runs
// while the tenant write lock can be taken. That is the window storeTraces
// uses to append to the trace being copied.
func installLockHeldMarshal(t *testing.T, store *Store) *atomic.Int32 {
	t.Helper()
	tenant := store.getTenant("")
	orig := marshalTraces
	t.Cleanup(func() { marshalTraces = orig })
	var copied atomic.Int32
	marshalTraces = func(td ptrace.Traces) ([]byte, error) {
		copied.Add(1)
		if tenant.mu.TryLock() {
			tenant.mu.Unlock()
			t.Errorf("copied a stored trace without holding the tenant lock (%d spans)", td.SpanCount())
		}
		return orig(td)
	}
	return &copied
}

func traceBatch(traceID pcommon.TraceID, spans int) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(conventions.ServiceNameKey, "race-svc")
	ss := rs.ScopeSpans().AppendEmpty()
	start := time.Unix(1_700_000_000, 0)
	for i := range spans {
		sp := ss.Spans().AppendEmpty()
		sp.SetTraceID(traceID)
		sp.SetSpanID(pcommon.SpanID{byte(i), byte(i >> 8), byte(spans), 1, 2, 3, 4, 5})
		sp.SetName("race-op")
		sp.SetStartTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Duration(i) * time.Microsecond)))
		sp.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Duration(i)*time.Microsecond + time.Millisecond)))
		sp.Attributes().PutStr("payload", "abcdefghijabcdefghijabcdefghijabcdefghij")
	}
	return td
}
