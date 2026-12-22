// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

func writeTraceSpans(t *testing.T, sw *SpanWriter, traceID model.TraceID, count int, payload int, sameSpanID bool) {
	t.Helper()
	body := strings.Repeat("x", payload)
	start := time.Now()
	for i := range count {
		span := createDummySpan()
		span.TraceID = traceID
		span.SpanID = model.SpanID(i + 1)
		if sameSpanID {
			span.SpanID = model.SpanID(1)
		}
		span.StartTime = start.Add(time.Duration(i) * time.Millisecond)
		// Warnings are not indexed, so the payload only grows the stored span.
		span.Warnings = []string{body}
		require.NoError(t, sw.WriteSpan(context.Background(), &span))
	}
}

func TestNewTraceReaderSetsTraceSizeLimits(t *testing.T) {
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		reader := NewTraceReader(store, cache, false)
		assert.Equal(t, defaultMaxSpansPerTrace, reader.maxSpansPerTrace)
		assert.Equal(t, int64(defaultMaxTraceBytes), reader.maxTraceBytes)
	})
}

func TestTraceReadRejectsTooManySpans(t *testing.T) {
	tests := []struct {
		name       string
		sameSpanID bool
	}{
		{name: "distinct span ids"},
		{name: "same span id with distinct start times", sameSpanID: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runWithBadger(t, func(store *badger.DB, t *testing.T) {
				cache := NewCacheStore(store, time.Hour)
				sw := NewSpanWriter(store, cache, time.Hour)
				reader := NewTraceReader(store, cache, false)
				reader.maxSpansPerTrace = 5

				atLimit := model.TraceID{High: 1}
				writeTraceSpans(t, sw, atLimit, 5, 0, tt.sameSpanID)
				tr, err := reader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: atLimit})
				require.NoError(t, err)
				assert.Len(t, tr.Spans, 5)

				overLimit := model.TraceID{High: 2}
				writeTraceSpans(t, sw, overLimit, 6, 0, tt.sameSpanID)
				tr, err = reader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: overLimit})
				require.ErrorIs(t, err, ErrTraceTooLarge)
				require.ErrorContains(t, err, "more than 5 spans")
				assert.Nil(t, tr)
			})
		})
	}
}

func TestTraceReadRejectsTooManyBytes(t *testing.T) {
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		reader := NewTraceReader(store, cache, false)
		reader.maxTraceBytes = 16 << 10

		small := model.TraceID{High: 1}
		writeTraceSpans(t, sw, small, 2, 4<<10, false)
		tr, err := reader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: small})
		require.NoError(t, err)
		assert.Len(t, tr.Spans, 2)

		large := model.TraceID{High: 2}
		writeTraceSpans(t, sw, large, 3, 8<<10, false)
		_, err = reader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: large})
		require.ErrorIs(t, err, ErrTraceTooLarge)
		require.ErrorContains(t, err, "bytes of span data")
	})
}

// Values above Badger's value threshold live in the value log; their size must
// still count toward the limit without the values being read.
func TestTraceReadRejectsValueLogSpansOverDefaultLimit(t *testing.T) {
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		reader := NewTraceReader(store, cache, false)

		traceID := model.TraceID{High: 1}
		writeTraceSpans(t, sw, traceID, 8, 3<<19, false)
		_, err := reader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: traceID})
		require.ErrorIs(t, err, ErrTraceTooLarge)
	})
}

func TestFindTracesRejectsTooLargeTrace(t *testing.T) {
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		reader := NewTraceReader(store, cache, false)
		reader.maxSpansPerTrace = 5

		writeTraceSpans(t, sw, model.TraceID{High: 1}, 6, 0, false)
		traces, err := reader.FindTraces(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "service",
			StartTimeMin: time.Now().Add(-time.Hour),
			StartTimeMax: time.Now().Add(time.Hour),
		})
		require.ErrorIs(t, err, ErrTraceTooLarge)
		assert.Empty(t, traces)
	})
}
