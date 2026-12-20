// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// GetTraces must refuse more than tracestore.MaxSearchDepth ids before it copies any
// stored trace, and it must marshal each distinct stored id once. Tenant.marshalTrace
// holds the tenant read lock around marshalTraces, so one marshal is one locked copy.

func TestGetTraces_RejectsOversizedIDListBeforeCopy(t *testing.T) {
	store := newLimitStore(t)
	id := writeOneTrace(t, store, pcommon.TraceID{1})
	copies := int(tracestore.MaxSearchDepth) + 1

	var marshals atomic.Int32
	restore := countMarshals(&marshals)
	defer restore()

	n, err := collectTraces(store.GetTraces(context.Background(), repeatID(id, copies, time.Time{}, time.Time{})...))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, n, "no trace is yielded before the request is refused")
	require.Zero(t, marshals.Load(), "no stored trace is copied before the request is refused")
}

func TestGetTraces_CopiesEachDistinctIDOnce(t *testing.T) {
	store := newLimitStore(t)
	first := writeOneTrace(t, store, pcommon.TraceID{1})
	second := writeOneTrace(t, store, pcommon.TraceID{2})
	start := time.Unix(10, 0).UTC()
	end := start.Add(time.Minute)

	params := repeatID(first, 20, start, end)
	params = append(params, repeatID(second, 20, start.Add(time.Second), end.Add(time.Second))...)

	var marshals atomic.Int32
	restore := countMarshals(&marshals)
	defer restore()

	n, err := collectTraces(store.GetTraces(context.Background(), params...))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, int32(2), marshals.Load(), "each distinct id is copied once under the tenant read lock")
}

func TestGetTraces_DuplicateIDsAtTheCapAreOneCopy(t *testing.T) {
	store := newLimitStore(t)
	id := writeOneTrace(t, store, pcommon.TraceID{7})

	var marshals atomic.Int32
	restore := countMarshals(&marshals)
	defer restore()

	n, err := collectTraces(store.GetTraces(context.Background(), repeatID(id, int(tracestore.MaxSearchDepth), time.Unix(1, 0), time.Unix(2, 0))...))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, int32(1), marshals.Load())
}

func newLimitStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 10}, tenancy.Options{})
	require.NoError(t, err)
	return store
}

func writeOneTrace(t *testing.T, store *Store, id pcommon.TraceID) pcommon.TraceID {
	t.Helper()
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(id)
	span.SetSpanID(pcommon.SpanID{1, 2, 3, 4, 5, 6, 7, 8})
	span.SetName("op")
	require.NoError(t, store.WriteTraces(context.Background(), td))
	return id
}

func repeatID(id pcommon.TraceID, n int, start, end time.Time) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, n)
	for i := range params {
		params[i] = tracestore.GetTraceParams{TraceID: id, Start: start, End: end}
	}
	return params
}

func collectTraces(seq func(yield func([]ptrace.Traces, error) bool)) (int, error) {
	var n int
	for batch, err := range seq {
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}

func countMarshals(n *atomic.Int32) func() {
	orig := marshalTraces
	marshalTraces = func(td ptrace.Traces) ([]byte, error) {
		n.Add(1)
		return orig(td)
	}
	return func() { marshalTraces = orig }
}
