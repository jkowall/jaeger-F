// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
)

// maxSearchWindow is the longest start-time span a ClickHouse span or trace search may cover.
// maxDurationSortWindow is the longest span a search may cover when duration is the first
// ORDER BY column. The spans table is ordered by (service_name, name, start_time), so a
// primary sort on duration reads every span in the window before LIMIT keeps one page.
const (
	maxSearchWindow       = 24 * time.Hour
	maxDurationSortWindow = time.Hour
)

func searchConn() *clickhousetest.Driver {
	return &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"SELECT": {Rows: &clickhousetest.Rows[string]{}},
		},
	}
}

func durationOrder() []tracestore.SpanSortOrder {
	return []tracestore.SpanSortOrder{
		tracestore.OrderBySpanField(expression.SpanFieldDuration, tracestore.SortDescending),
	}
}

func TestClickHouseReader_RejectsUnboundedSearchWindow(t *testing.T) {
	start := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	attackEnd := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	attrs := pcommon.NewMap()
	attrs.PutStr("http.status_code", "no-such-value")

	tests := []struct {
		name string
		run  func(t *testing.T, conn *clickhousetest.Driver, reader *Reader)
	}{
		{
			name: "span search ordered by duration over decades",
			run: func(t *testing.T, conn *clickhousetest.Driver, reader *Reader) {
				var got error
				for _, err := range reader.FindSpans(context.Background(), tracestore.SpanQueryParams{
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					OrderBy:      durationOrder(),
					Pagination:   tracestore.Pagination{PageSize: 1},
				}) {
					got = err
				}
				require.ErrorIs(t, got, tracestore.ErrInvalidQuery)
				require.ErrorContains(t, got, "window")
				assert.Empty(t, conn.RecordedQueries)
			},
		},
		{
			name: "span search over one hour plus a nanosecond ordered by duration",
			run: func(t *testing.T, conn *clickhousetest.Driver, reader *Reader) {
				var got error
				for _, err := range reader.FindSpans(context.Background(), tracestore.SpanQueryParams{
					StartTimeMin: start,
					StartTimeMax: start.Add(maxDurationSortWindow + time.Nanosecond),
					OrderBy:      durationOrder(),
					Pagination:   tracestore.Pagination{PageSize: 1},
				}) {
					got = err
				}
				require.ErrorIs(t, got, tracestore.ErrInvalidQuery)
				require.ErrorContains(t, got, "window")
				assert.Empty(t, conn.RecordedQueries)
			},
		},
		{
			name: "trace search whose duration filter matches almost nothing",
			run: func(t *testing.T, conn *clickhousetest.Driver, reader *Reader) {
				var got error
				for _, err := range reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
					ServiceName:  "frontend",
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					DurationMin:  1000 * time.Hour,
					SearchDepth:  1,
					Attributes:   pcommon.NewMap(),
				}) {
					got = err
				}
				require.ErrorIs(t, got, tracestore.ErrInvalidQuery)
				require.ErrorContains(t, got, "window")
				assert.Empty(t, conn.RecordedQueries)
			},
		},
		{
			name: "trace id search with an attribute filter over the same window",
			run: func(t *testing.T, conn *clickhousetest.Driver, reader *Reader) {
				var got error
				for _, err := range reader.FindTraceIDs(context.Background(), tracestore.TraceQueryParams{
					StartTimeMin: start,
					StartTimeMax: attackEnd,
					Attributes:   attrs,
					SearchDepth:  1,
				}) {
					got = err
				}
				require.ErrorIs(t, got, tracestore.ErrInvalidQuery)
				require.ErrorContains(t, got, "window")
				assert.Empty(t, conn.RecordedQueries)
			},
		},
		{
			name: "trace search one nanosecond past the maximum window",
			run: func(t *testing.T, conn *clickhousetest.Driver, reader *Reader) {
				var got error
				for _, err := range reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
					ServiceName:  "frontend",
					StartTimeMin: start,
					StartTimeMax: start.Add(maxSearchWindow + time.Nanosecond),
					SearchDepth:  1,
					Attributes:   pcommon.NewMap(),
				}) {
					got = err
				}
				require.ErrorIs(t, got, tracestore.ErrInvalidQuery)
				assert.Empty(t, conn.RecordedQueries)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := searchConn()
			tt.run(t, conn, NewReader(conn, NestedLayout{}, testReaderConfig))
		})
	}
}

func TestClickHouseReader_AllowsBoundedSearchWindow(t *testing.T) {
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("duration sort at the short limit still orders by duration and limits the page", func(t *testing.T) {
		conn := searchConn()
		reader := NewReader(conn, NestedLayout{}, testReaderConfig)
		end := start.Add(maxDurationSortWindow)
		var got error
		for _, err := range reader.FindSpans(context.Background(), tracestore.SpanQueryParams{
			StartTimeMin: start,
			StartTimeMax: end,
			OrderBy:      durationOrder(),
			Pagination:   tracestore.Pagination{PageSize: 1},
		}) {
			got = err
		}
		require.NoError(t, got)
		require.Len(t, conn.RecordedQueries, 1)
		assert.Contains(t, conn.RecordedQueries[0], "ORDER BY s.duration DESC")
		assert.Contains(t, conn.RecordedQueries[0], "LIMIT ?")
		args := conn.RecordedArgs[0]
		assert.Equal(t, uint64(2), args[len(args)-1])
		assert.Contains(t, args, start.UnixNano())
		assert.Contains(t, args, end.UnixNano())
	})

	t.Run("start time sort may cover the full search window", func(t *testing.T) {
		conn := searchConn()
		reader := NewReader(conn, NestedLayout{}, testReaderConfig)
		end := start.Add(maxSearchWindow)
		var got error
		for _, err := range reader.FindSpans(context.Background(), tracestore.SpanQueryParams{
			StartTimeMin: start,
			StartTimeMax: end,
			Pagination:   tracestore.Pagination{PageSize: 1},
		}) {
			got = err
		}
		require.NoError(t, got)
		require.NotEmpty(t, conn.RecordedQueries)
		assert.Contains(t, conn.RecordedQueries[0], "ORDER BY s.start_time")
		assert.Contains(t, conn.RecordedArgs[0], start.UnixNano())
		assert.Contains(t, conn.RecordedArgs[0], end.UnixNano())
	})

	t.Run("trace search at the maximum window still reads that window", func(t *testing.T) {
		conn := searchConn()
		reader := NewReader(conn, NestedLayout{}, testReaderConfig)
		end := start.Add(maxSearchWindow)
		var got error
		for _, err := range reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
			ServiceName:  "frontend",
			StartTimeMin: start,
			StartTimeMax: end,
			DurationMin:  1000 * time.Hour,
			SearchDepth:  1,
			Attributes:   pcommon.NewMap(),
		}) {
			got = err
		}
		require.NoError(t, got)
		require.NotEmpty(t, conn.RecordedQueries)
		assert.Contains(t, conn.RecordedQueries[0], "s.duration >=")
		assert.Contains(t, conn.RecordedQueries[0], "LIMIT ?")
		assert.Contains(t, conn.RecordedArgs[0], start)
		assert.Contains(t, conn.RecordedArgs[0], end)
		assert.Equal(t, uint32(1), conn.RecordedArgs[0][len(conn.RecordedArgs[0])-1])
	})
}
