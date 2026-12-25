// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"encoding/binary"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jiter"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// These tests are the spec for bounding trace assembly. They fail while a trace
// read copies every span into one in-memory trace, including when max_trace_size
// is left at zero, when the caller sets raw traces, and when a positive cap is
// set but the storage iterator is still drained.

const (
	assemblyCap   = 4
	assemblySpans = 20
)

func TestBoundedTraceAssemblyGetTraces(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(rawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				spans, reads, err := readGetTraces(t, raw, 3, false)
				require.NoError(t, err)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				spans, reads, err := readGetTraces(t, raw, assemblySpans, false)
				assertAssemblyStopped(t, spans, reads, err)
			})
			t.Run("one storage chunk bigger than the cap", func(t *testing.T) {
				spans, reads, err := readGetTraces(t, raw, assemblySpans, true)
				require.LessOrEqual(t, reads, 1)
				assertSpanCountBounded(t, spans, err)
			})
		})
	}
}

func TestBoundedTraceAssemblyFindTraces(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(rawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				spans, reads, err := readFindTraces(t, raw, 3, false)
				require.NoError(t, err)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				spans, reads, err := readFindTraces(t, raw, assemblySpans, false)
				assertAssemblyStopped(t, spans, reads, err)
			})
			t.Run("one storage chunk bigger than the cap", func(t *testing.T) {
				spans, reads, err := readFindTraces(t, raw, assemblySpans, true)
				require.LessOrEqual(t, reads, 1)
				assertSpanCountBounded(t, spans, err)
			})
		})
	}
}

func TestBoundedTraceAssemblyFindTraceSummaries(t *testing.T) {
	t.Run("unpaginated fallback", func(t *testing.T) {
		t.Run("under the cap", func(t *testing.T) {
			spans, reads, err := readSummaries(t, false, 3)
			require.NoError(t, err)
			require.Equal(t, 3, spans)
			require.Equal(t, 3, reads)
		})
		t.Run("one span per storage chunk", func(t *testing.T) {
			spans, reads, err := readSummaries(t, false, assemblySpans)
			assertAssemblyStopped(t, spans, reads, err)
		})
	})
	t.Run("paginated fallback loads traces with GetTraces", func(t *testing.T) {
		t.Run("under the cap", func(t *testing.T) {
			spans, reads, err := readSummaries(t, true, 3)
			require.NoError(t, err)
			require.Equal(t, 3, spans)
			require.Equal(t, 3, reads)
		})
		t.Run("one span per storage chunk", func(t *testing.T) {
			spans, reads, err := readSummaries(t, true, assemblySpans)
			assertAssemblyStopped(t, spans, reads, err)
		})
	})
}

func assertAssemblyStopped(t *testing.T, spans, reads int, err error) {
	t.Helper()
	require.Positive(t, reads, "the storage iterator was never read")
	require.LessOrEqual(t, reads, assemblyCap+1, "spans were still read after the cap; reads=%d spans=%d err=%v", reads, spans, err)
	require.Less(t, reads, assemblySpans)
	assertSpanCountBounded(t, spans, err)
}

func assertSpanCountBounded(t *testing.T, spans int, err error) {
	t.Helper()
	require.LessOrEqual(t, spans, assemblyCap, "assembled span count exceeds the cap (err=%v)", err)
	if err == nil {
		require.Positive(t, spans)
	}
}

func readGetTraces(t *testing.T, raw bool, n int, oneChunk bool) (int, int, error) {
	t.Helper()
	reader, reads := chunkedReader(n, oneChunk)
	qs := NewQueryService(reader, &depstoremocks.Reader{}, QueryServiceOptions{MaxTraceSize: assemblyCap})
	seq := qs.GetTraces(context.Background(), GetTraceParams{
		TraceIDs:  []tracestore.GetTraceParams{{TraceID: assemblyTraceID}},
		RawTraces: raw,
	})
	traces, err := jiter.FlattenWithErrors(seq)
	return countSpans(traces), *reads, err
}

func readFindTraces(t *testing.T, raw bool, n int, oneChunk bool) (int, int, error) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("FindTraces", mock.Anything, mock.Anything).
		Return(chunkSeq(&reads, assemblyTraceID, n, oneChunk)).Once()
	qs := NewQueryService(reader, &depstoremocks.Reader{}, QueryServiceOptions{MaxTraceSize: assemblyCap})
	seq := qs.FindTraces(context.Background(), assemblyQuery(raw))
	traces, err := jiter.FlattenWithErrors(seq)
	return countSpans(traces), reads, err
}

func readSummaries(t *testing.T, paginated bool, n int) (int, int, error) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	if paginated {
		enablePagination(t)
		reader.On("SearchCapabilities", mock.Anything).
			Return(tracestore.SearchCapabilities{Paginated: true}, nil).Maybe()
	}
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return((tracestore.UnsupportedTraceSummaries{}).FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{})).Once()
	if paginated {
		reader.On("FindTraceIDs", mock.Anything, mock.Anything).
			Return(oneTraceIDPage(assemblyTraceID)).Once()
		reader.On("GetTraces", mock.Anything, mock.Anything).
			Return(chunkSeq(&reads, assemblyTraceID, n, false)).Once()
	} else {
		reader.On("FindTraces", mock.Anything, mock.Anything).
			Return(chunkSeq(&reads, assemblyTraceID, n, false)).Once()
	}
	qs := NewQueryService(reader, &depstoremocks.Reader{}, QueryServiceOptions{MaxTraceSize: assemblyCap})
	query := assemblyQuery(false)
	if paginated {
		query.Pagination = &Pagination{PageSize: 10}
	}
	var spans int
	for chunk, err := range qs.FindTraceSummaries(context.Background(), query) {
		if err != nil {
			return spans, reads, err
		}
		for _, summary := range chunk.Results {
			spans += summary.SpanCount
		}
	}
	return spans, reads, nil
}

func chunkedReader(n int, oneChunk bool) (*tracestoremocks.Reader, *int) {
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(chunkSeq(&reads, assemblyTraceID, n, oneChunk)).Maybe()
	return reader, &reads
}

func chunkSeq(reads *int, traceID pcommon.TraceID, n int, oneChunk bool) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		if oneChunk {
			*reads++
			yield([]ptrace.Traces{assemblyTrace(traceID, n)}, nil)
			return
		}
		for i := 0; i < n; i++ {
			*reads++
			if !yield([]ptrace.Traces{assemblyTrace(traceID, 1, i)}, nil) {
				return
			}
		}
	}
}

func oneTraceIDPage(traceID pcommon.TraceID) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
			Results: []tracestore.FoundTraceID{{TraceID: traceID}},
		}, nil)
	}
}

func assemblyQuery(raw bool) TraceQueryParams {
	return TraceQueryParams{
		ServiceName:  "frontend",
		Attributes:   pcommon.NewMap(),
		StartTimeMin: assemblyWindowMin,
		StartTimeMax: assemblyWindowMax,
		RawTraces:    raw,
	}
}

func countSpans(traces []ptrace.Traces) int {
	n := 0
	for _, td := range traces {
		n += td.SpanCount()
	}
	return n
}

func rawName(raw bool) string {
	if raw {
		return "raw traces"
	}
	return "aggregated"
}

var (
	assemblyTraceID   = pcommon.TraceID{15: 1}
	assemblyWindowMin = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	assemblyWindowMax = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	assemblyStart     = pcommon.NewTimestampFromTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
)

func assemblyTrace(traceID pcommon.TraceID, spans int, first ...int) ptrace.Traces {
	offset := 0
	if len(first) > 0 {
		offset = first[0]
	}
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	for i := 0; i < spans; i++ {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(traceID)
		var sid [8]byte
		binary.BigEndian.PutUint64(sid[:], uint64(offset+i+1))
		span.SetSpanID(sid)
		span.SetName("op")
		span.SetStartTimestamp(assemblyStart)
		span.SetEndTimestamp(assemblyStart + pcommon.Timestamp(time.Millisecond))
	}
	return td
}
