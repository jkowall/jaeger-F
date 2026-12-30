// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	dependencystoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// maxSearchWindow is the longest start-time span the query service accepts.
// maxDurationSortWindow is the longest span it accepts when duration is the first sort term.
const (
	maxSearchWindow       = 24 * time.Hour
	maxDurationSortWindow = time.Hour
)

func emptySpans() iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(func(tracestore.PageChunk[ptrace.Traces], error) bool) {}
}

func emptyTraces() iter.Seq2[[]ptrace.Traces, error] {
	return func(func([]ptrace.Traces, error) bool) {}
}

func emptySummaries() iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return func(func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {}
}

func windowReader(t *testing.T) *tracestoremocks.Reader {
	t.Helper()
	reader := &tracestoremocks.Reader{}
	reader.Test(t)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{
		WithoutServiceName: true,
		SpanSearch:         true,
		SpanSorting:        true,
	}, nil).Maybe()
	reader.On("FindSpans", mock.Anything, mock.Anything).Return(emptySpans()).Maybe()
	reader.On("FindTraces", mock.Anything, mock.Anything).Return(emptyTraces()).Maybe()
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).Return(emptySummaries()).Maybe()
	return reader
}

func windowService(t *testing.T) (*QueryService, *tracestoremocks.Reader) {
	t.Helper()
	reader := windowReader(t)
	return NewQueryService(reader, &dependencystoremocks.Reader{}, QueryServiceOptions{}), reader
}

func durationOrder() []tracestore.SpanSortOrder {
	return []tracestore.SpanSortOrder{
		tracestore.OrderBySpanField("duration", tracestore.SortDescending),
	}
}

func TestQueryService_RejectsUnboundedSearchWindow(t *testing.T) {
	start := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	attackEnd := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	attrs := pcommon.NewMap()
	attrs.PutStr("http.status_code", "no-such-value")

	tests := []struct {
		name string
		call func(qs *QueryService) error
	}{
		{
			name: "span search ordered by duration",
			call: func(qs *QueryService) error {
				var got error
				for _, err := range qs.FindSpans(t.Context(), SpanQueryParams{
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					OrderBy:      durationOrder(),
					Pagination:   Pagination{PageSize: 1},
				}) {
					got = err
				}
				return got
			},
		},
		{
			name: "span search ordered by duration just past the short limit",
			call: func(qs *QueryService) error {
				var got error
				for _, err := range qs.FindSpans(t.Context(), SpanQueryParams{
					StartTimeMin: start,
					StartTimeMax: start.Add(maxDurationSortWindow + time.Nanosecond),
					OrderBy:      durationOrder(),
				}) {
					got = err
				}
				return got
			},
		},
		{
			name: "trace search with a duration filter",
			call: func(qs *QueryService) error {
				var got error
				for _, err := range qs.FindTraces(t.Context(), TraceQueryParams{
					ServiceName:  "frontend",
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					DurationMin:  1000 * time.Hour,
				}) {
					got = err
				}
				return got
			},
		},
		{
			name: "trace search with an attribute filter",
			call: func(qs *QueryService) error {
				var got error
				for _, err := range qs.FindTraces(t.Context(), TraceQueryParams{
					ServiceName:  "frontend",
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					Attributes:   attrs,
				}) {
					got = err
				}
				return got
			},
		},
		{
			name: "trace summaries over the same window",
			call: func(qs *QueryService) error {
				var got error
				for _, err := range qs.FindTraceSummaries(t.Context(), TraceQueryParams{
					ServiceName:  "frontend",
					StartTimeMin: start,
					StartTimeMax: start.Add(maxSearchWindow + time.Nanosecond),
					DurationMin:  1000 * time.Hour,
				}) {
					got = err
				}
				return got
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qs, reader := windowService(t)
			err := tt.call(qs)
			require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
			require.ErrorContains(t, err, "window")
			assert.Empty(t, reader.Calls, "the reader is not asked before the window is refused")
		})
	}
}

func TestQueryService_AllowsBoundedSearchWindow(t *testing.T) {
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("duration sort at the short limit reaches storage unchanged", func(t *testing.T) {
		qs, reader := windowService(t)
		end := start.Add(maxDurationSortWindow)
		var got error
		for _, err := range qs.FindSpans(t.Context(), SpanQueryParams{
			StartTimeMin: start,
			StartTimeMax: end,
			OrderBy:      durationOrder(),
			Pagination:   Pagination{PageSize: 1},
		}) {
			got = err
		}
		require.NoError(t, got)
		require.NotEmpty(t, reader.Calls)
		var saw bool
		want := tracestore.OrderBySpanField("duration", tracestore.SortDescending)
		for _, call := range reader.Calls {
			if call.Method != "FindSpans" {
				continue
			}
			saw = true
			query := call.Arguments.Get(1).(tracestore.SpanQueryParams)
			assert.True(t, start.Equal(query.StartTimeMin))
			assert.True(t, end.Equal(query.StartTimeMax))
			require.NotEmpty(t, query.OrderBy)
			assert.Equal(t, want.Direction, query.OrderBy[0].Direction)
			assert.Equal(t, want.Expression, query.OrderBy[0].Expression)
		}
		require.True(t, saw)
	})

	t.Run("start time sort may cover the full search window", func(t *testing.T) {
		qs, reader := windowService(t)
		end := start.Add(maxSearchWindow)
		var got error
		for _, err := range qs.FindSpans(t.Context(), SpanQueryParams{
			StartTimeMin: start,
			StartTimeMax: end,
			Pagination:   Pagination{PageSize: 1},
		}) {
			got = err
		}
		require.NoError(t, got)
		require.NotEmpty(t, reader.Calls)
	})
}
