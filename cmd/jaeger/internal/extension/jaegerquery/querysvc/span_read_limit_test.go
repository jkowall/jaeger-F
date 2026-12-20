// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// TestQueryServiceStopsReadingAtMaxTraceSize checks every query-service read
// that assembles a trace from storage batches. A positive MaxTraceSize must
// stop the storage iterator, including raw traces and the summary fallback,
// which otherwise decode every batch before discarding the tail.
func TestQueryServiceStopsReadingAtMaxTraceSize(t *testing.T) {
	const (
		maxSize = 4
		offered = 20
	)
	traceID := pcommon.TraceID{15: 1}
	window := TraceQueryParams{
		ServiceName:  "frontend",
		Attributes:   pcommon.NewMap(),
		StartTimeMin: time.Unix(1_700_000_000, 0),
		StartTimeMax: time.Unix(1_700_000_100, 0),
	}

	t.Run("get traces", func(t *testing.T) {
		reader := newSpanFloodReader(traceID, offered)
		qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceSize: maxSize})
		retained := 0
		for traces, err := range qs.GetTraces(context.Background(), GetTraceParams{
			TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}},
		}) {
			require.NoError(t, err)
			retained += countTraceSpans(traces)
		}
		requireReadStopped(t, retained, reader.pulled, maxSize, offered)
	})

	t.Run("get raw traces", func(t *testing.T) {
		reader := newSpanFloodReader(traceID, offered)
		qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceSize: maxSize})
		retained := 0
		for traces, err := range qs.GetTraces(context.Background(), GetTraceParams{
			TraceIDs:  []tracestore.GetTraceParams{{TraceID: traceID}},
			RawTraces: true,
		}) {
			require.NoError(t, err)
			retained += countTraceSpans(traces)
		}
		requireReadStopped(t, retained, reader.pulled, maxSize, offered)
	})

	t.Run("find traces", func(t *testing.T) {
		reader := newSpanFloodReader(traceID, offered)
		qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceSize: maxSize})
		retained := 0
		for traces, err := range qs.FindTraces(context.Background(), window) {
			require.NoError(t, err)
			retained += countTraceSpans(traces)
		}
		requireReadStopped(t, retained, reader.pulled, maxSize, offered)
	})

	t.Run("find raw traces", func(t *testing.T) {
		reader := newSpanFloodReader(traceID, offered)
		qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceSize: maxSize})
		query := window
		query.RawTraces = true
		retained := 0
		for traces, err := range qs.FindTraces(context.Background(), query) {
			require.NoError(t, err)
			retained += countTraceSpans(traces)
		}
		requireReadStopped(t, retained, reader.pulled, maxSize, offered)
	})

	t.Run("find trace summaries", func(t *testing.T) {
		reader := newSpanFloodReader(traceID, offered)
		qs := NewQueryService(reader, nil, QueryServiceOptions{MaxTraceSize: maxSize})
		retained := 0
		summaries := 0
		for chunk, err := range qs.FindTraceSummaries(context.Background(), window) {
			require.NoError(t, err)
			for _, summary := range chunk.Results {
				summaries++
				retained += summary.SpanCount
			}
		}
		require.Positive(t, summaries)
		requireReadStopped(t, retained, reader.pulled, maxSize, offered)
	})
}

func requireReadStopped(t *testing.T, retained, pulled, maxSize, offered int) {
	t.Helper()
	require.Positive(t, retained)
	require.LessOrEqual(t, retained, maxSize)
	require.LessOrEqual(t, pulled, maxSize+1)
	require.Less(t, pulled, offered)
}

func countTraceSpans(traces []ptrace.Traces) int {
	n := 0
	for _, trace := range traces {
		n += trace.SpanCount()
	}
	return n
}

// spanFloodReader yields one span of a single trace per pull, and reports that
// it cannot summarize natively so FindTraceSummaries falls back to FindTraces.
type spanFloodReader struct {
	traceID pcommon.TraceID
	offered int
	pulled  int
}

func newSpanFloodReader(traceID pcommon.TraceID, offered int) *spanFloodReader {
	return &spanFloodReader{traceID: traceID, offered: offered}
}

func (r *spanFloodReader) GetTraces(context.Context, ...tracestore.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	return r.pull
}

func (r *spanFloodReader) FindTraces(context.Context, tracestore.TraceQueryParams) iter.Seq2[[]ptrace.Traces, error] {
	return r.pull
}

func (r *spanFloodReader) pull(yield func([]ptrace.Traces, error) bool) {
	for i := 1; i <= r.offered; i++ {
		r.pulled++
		if !yield([]ptrace.Traces{floodSpan(r.traceID, i)}, nil) {
			return
		}
	}
}

func (r *spanFloodReader) FindTraceSummaries(context.Context, tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("no native summaries: %w", errors.ErrUnsupported))
	}
}

func (*spanFloodReader) FindTraceIDs(context.Context, tracestore.TraceQueryParams) iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {}
}

func (*spanFloodReader) FindSpans(context.Context, tracestore.SpanQueryParams) iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(func(tracestore.PageChunk[ptrace.Traces], error) bool) {}
}

func (*spanFloodReader) GetServices(context.Context) ([]string, error) {
	return []string{"frontend"}, nil
}

func (*spanFloodReader) GetOperations(context.Context, tracestore.OperationQueryParams) ([]tracestore.Operation, error) {
	return nil, nil
}

func (*spanFloodReader) SearchCapabilities(context.Context) (tracestore.SearchCapabilities, error) {
	return tracestore.SearchCapabilities{WithoutServiceName: true}, nil
}

func floodSpan(traceID pcommon.TraceID, n int) ptrace.Traces {
	trace := ptrace.NewTraces()
	resource := trace.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "frontend")
	span := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	var spanID pcommon.SpanID
	spanID[6] = byte(n >> 8)
	spanID[7] = byte(n)
	span.SetSpanID(spanID)
	span.SetName("GET /api")
	start := time.Unix(1_700_000_000, 0).UTC()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	return trace
}
