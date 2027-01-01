// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// TestFindSpans_ZeroPageSizeRejectedWithoutCopyingStore pins the in-memory
// reader's half of a remote-storage span search with no page size. A zero
// page size is the same malformed request trace-id search already refuses.
// The refusal has to happen before the reader copies the store: copying every
// matching span under the tenant read lock is the denial of service.
func TestFindSpans_ZeroPageSizeRejectedWithoutCopyingStore(t *testing.T) {
	const (
		spans    = 8
		blobSize = 256 << 10
		// A deep copy of the stored blobs is several times this budget. An
		// immediate refusal is not.
		allocBudget = 512 << 10
	)
	store := writeSpans(t, spans, blobSize)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	count, token, err := collectFindSpans(store, tracestore.SpanQueryParams{})

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	alloc := after.TotalAlloc - before.TotalAlloc
	if !errors.Is(err, tracestore.ErrPaginationInvalid) {
		t.Fatalf("FindSpans with page size 0 returned %d spans (token %q, alloc %d) and err=%v; want %v and no copy of the store",
			count, token, alloc, err, tracestore.ErrPaginationInvalid)
	}
	assert.ErrorContains(t, err, "page size must be greater than 0")
	assert.Zero(t, count, "a refused search must not yield the stored spans")
	assert.Empty(t, token)
	assert.Less(t, alloc, uint64(allocBudget),
		"refusing a zero page size must not copy the stored spans")

	// A writer has to make progress while that search runs. Holding the tenant
	// read lock across a full-store copy stalls ingestion for the copy.
	searchDone := make(chan error, 1)
	go func() {
		_, _, searchErr := collectFindSpans(store, tracestore.SpanQueryParams{})
		searchDone <- searchErr
	}()
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- store.WriteTraces(context.Background(), oneSpan(spans+1))
	}()
	select {
	case writeErr := <-writeDone:
		require.NoError(t, writeErr)
	case <-time.After(time.Second):
		t.Fatal("WriteTraces blocked while FindSpans handled a zero page size")
	}
	select {
	case searchErr := <-searchDone:
		require.ErrorIs(t, searchErr, tracestore.ErrPaginationInvalid)
	case <-time.After(time.Second):
		t.Fatal("FindSpans did not return for a zero page size")
	}
}

// TestFindSpans_PageSizeAboveMaxIsClamped pins that the reader copies at most
// tracestore.MaxPageSize spans, including when the caller asks for more.
func TestFindSpans_PageSizeAboveMaxIsClamped(t *testing.T) {
	stored := int(tracestore.MaxPageSize) + 1
	store := writeSpans(t, stored, 0)

	count, token, err := collectFindSpans(store, tracestore.SpanQueryParams{
		Pagination: tracestore.Pagination{PageSize: tracestore.MaxPageSize + 1},
	})
	require.NoError(t, err)
	assert.Equal(t, int(tracestore.MaxPageSize), count)
	assert.NotEmpty(t, token, "a span left past the maximum page still needs a cursor")
}

func collectFindSpans(store *Store, query tracestore.SpanQueryParams) (int, tracestore.PageToken, error) {
	var count int
	var token tracestore.PageToken
	for chunk, err := range store.FindSpans(context.Background(), query) {
		if err != nil {
			return count, token, err
		}
		count += spanCount(chunk.Results)
		token = chunk.NextPageToken
	}
	return count, token, nil
}

func spanCount(td ptrace.Traces) int {
	n := 0
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			n += ss.Spans().Len()
		}
	}
	return n
}

func writeSpans(t *testing.T, n, blobSize int) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 4}, tenancy.Options{})
	require.NoError(t, err)
	require.NoError(t, store.WriteTraces(context.Background(), spans(n, blobSize)))
	return store
}

func spans(n, blobSize int) ptrace.Traces {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	blob := make([]byte, blobSize)
	for i := range n {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(pcommon.TraceID{1})
		var sid pcommon.SpanID
		binary.BigEndian.PutUint64(sid[:], uint64(i+1))
		span.SetSpanID(sid)
		span.SetName("op")
		ts := base.Add(time.Duration(i) * time.Microsecond)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(ts))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Microsecond)))
		if blobSize > 0 {
			span.Attributes().PutEmptyBytes("blob").FromRaw(blob)
		}
	}
	return traces
}

func oneSpan(id int) ptrace.Traces {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{2})
	var sid pcommon.SpanID
	binary.BigEndian.PutUint64(sid[:], uint64(id))
	span.SetSpanID(sid)
	span.SetName("write")
	ts := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(ts))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Millisecond)))
	return traces
}
