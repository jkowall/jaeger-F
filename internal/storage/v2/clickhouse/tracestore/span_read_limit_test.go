// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// spanSelectLimitClause matches the row cap on a span select. The bound is either
// a positional argument or an integer literal.
var spanSelectLimitClause = regexp.MustCompile(`(?i)\bLIMIT\s+(\?|\d+)\b`)

// TestSpanSelectStopsAtCap is the trace-read half of a trace that was grown by
// repeating writes. GetTraces and FindTraces, for both attribute layouts, must
// put a finite LIMIT on the span select and stop scanning once that many rows
// have been read. FindSpans is not covered here: its select already ends in
// LIMIT pageSize+1, and pageSize is clamped to tracestore.MaxPageSize.
func TestSpanSelectStopsAtCap(t *testing.T) {
	stored := int(tracestore.MaxPageSize) + 1
	rows := spanRowsForTrace(traceIDHex1, stored)
	start := now.Add(-time.Hour)
	end := now

	t.Run("writes of one trace id stay distinct rows", func(t *testing.T) {
		batch := &clickhousetest.Batch{}
		conn := &clickhousetest.Driver{
			BatchResponses: map[string]*clickhousetest.BatchResponse{
				"INSERT INTO": {Batch: batch},
			},
		}
		writer := NewWriter(conn, NestedLayout{})
		first := pcommon.SpanID{7: 1}
		second := pcommon.SpanID{7: 2}
		require.NoError(t, writer.WriteTraces(context.Background(), oneSpan(traceID, first)))
		require.NoError(t, writer.WriteTraces(context.Background(), oneSpan(traceID, second)))
		require.Len(t, batch.Appended, 2)
		require.Equal(t, traceID.String(), batch.Appended[0][1])
		require.Equal(t, traceID.String(), batch.Appended[1][1])
		require.NotEqual(t, batch.Appended[0][0], batch.Appended[1][0])
	})

	cases := []struct {
		name   string
		layout AttributeLayout
		params tracestore.GetTraceParams
	}{
		{
			name:   "get nested",
			layout: NestedLayout{},
			params: tracestore.GetTraceParams{TraceID: traceID},
		},
		{
			name:   "get nested with time range",
			layout: NestedLayout{},
			params: tracestore.GetTraceParams{TraceID: traceID, Start: start, End: end},
		},
		{
			name:   "get map with time range",
			layout: MapLayout{},
			params: tracestore.GetTraceParams{TraceID: traceID, Start: start, End: end},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spans := &clickhousetest.Rows[*dbmodel.SpanRow]{Data: rows, ScanFn: scanSpanRowFn()}
			conn := spanReadDriver(spans, nil)
			reader := NewReader(conn, tc.layout, testReaderConfig)
			got, err := jiter.FlattenWithErrors(reader.GetTraces(context.Background(), tc.params))
			require.NoError(t, err)
			query, args := spanSelectCall(conn.RecordedQueries, conn.RecordedArgs)
			requireSpanReadCapped(t, query, args, spans, countSpans(got))
		})
	}

	findCases := []struct {
		name   string
		layout AttributeLayout
		bounds [][]any
	}{
		{
			name:   "find nested",
			layout: NestedLayout{},
			bounds: [][]any{{traceIDHex1, start, end}},
		},
		{
			name:   "find nested without trace bounds",
			layout: NestedLayout{},
			bounds: [][]any{{traceIDHex1, time.Time{}, time.Time{}}},
		},
		{
			name:   "find map",
			layout: MapLayout{},
			bounds: [][]any{{traceIDHex1, start, end}},
		},
	}
	for _, tc := range findCases {
		t.Run(tc.name, func(t *testing.T) {
			spans := &clickhousetest.Rows[*dbmodel.SpanRow]{Data: rows, ScanFn: scanSpanRowFn()}
			conn := spanReadDriver(spans, tc.bounds)
			reader := NewReader(conn, tc.layout, testReaderConfig)
			got, err := jiter.FlattenWithErrors(reader.FindTraces(context.Background(), tracestore.TraceQueryParams{
				ServiceName: "frontend",
				Attributes:  pcommon.NewMap(),
				SearchDepth: 1,
			}))
			require.NoError(t, err)
			query, args := spanSelectCall(conn.RecordedQueries, conn.RecordedArgs)
			requireSpanReadCapped(t, query, args, spans, countSpans(got))
		})
	}
}

func spanReadDriver(spans *clickhousetest.Rows[*dbmodel.SpanRow], bounds [][]any) *clickhousetest.Driver {
	if bounds == nil {
		bounds = [][]any{{traceIDHex1, time.Time{}, time.Time{}}}
	}
	return &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"WHERE 1=1": {Rows: &clickhousetest.Rows[[]any]{
				Data:   [][]any{{traceIDHex1}},
				ScanFn: scanTraceIDFn(),
			}},
			"trace_id_timestamps": {Rows: &clickhousetest.Rows[[]any]{
				Data:   bounds,
				ScanFn: scanTraceIDFn(),
			}},
			"parent_span_id": {Rows: spans},
		},
	}
}

func requireSpanReadCapped(t *testing.T, query string, args []any, rows *clickhousetest.Rows[*dbmodel.SpanRow], gotSpans int) {
	t.Helper()
	require.NotEmpty(t, query, "span select was not issued")
	limit, ok := spanSelectLimit(query, args)
	require.Truef(t, ok, "span select has no row limit:\n%s", query)
	require.Positive(t, limit)
	require.LessOrEqual(t, limit, uint64(tracestore.MaxPageSize))
	require.LessOrEqualf(t, uint64(rows.Index), limit, "reader scanned %d span rows after a limit of %d", rows.Index, limit)
	require.Less(t, rows.Index, len(rows.Data), "reader scanned every stored span row")
	require.LessOrEqual(t, uint64(gotSpans), limit)
	require.Less(t, gotSpans, len(rows.Data))
}

func spanSelectCall(queries []string, args [][]any) (string, []any) {
	for i, query := range queries {
		if strings.Contains(query, "parent_span_id") {
			if i < len(args) {
				return query, args[i]
			}
			return query, nil
		}
	}
	return "", nil
}

func spanSelectLimit(query string, args []any) (uint64, bool) {
	normalized := strings.Join(strings.Fields(query), " ")
	matches := spanSelectLimitClause.FindAllStringSubmatchIndex(normalized, -1)
	if len(matches) == 0 {
		return 0, false
	}
	// A span select has one LIMIT. The last match is that clause when a
	// comment or a nested fragment also contains the word.
	match := matches[len(matches)-1]
	token := normalized[match[2]:match[3]]
	if !strings.EqualFold(token, "?") {
		n, err := strconv.ParseUint(token, 10, 64)
		if err != nil || n == 0 {
			return 0, false
		}
		return n, true
	}
	index := strings.Count(normalized[:match[2]], "?")
	if index >= len(args) {
		return 0, false
	}
	return positiveUint(args[index])
}

func positiveUint(v any) (uint64, bool) {
	switch n := v.(type) {
	case int:
		if n <= 0 {
			return 0, false
		}
		return uint64(n), true
	case int32:
		if n <= 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n <= 0 {
			return 0, false
		}
		return uint64(n), true
	case uint:
		if n == 0 {
			return 0, false
		}
		return uint64(n), true
	case uint32:
		if n == 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		if n == 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func spanRowsForTrace(traceHex string, n int) []*dbmodel.SpanRow {
	rows := make([]*dbmodel.SpanRow, n)
	for i := range rows {
		rows[i] = &dbmodel.SpanRow{
			ID:          fmt.Sprintf("%016x", i+1),
			TraceID:     traceHex,
			Name:        "GET /api",
			Kind:        "server",
			StartTime:   now,
			StatusCode:  "Ok",
			Duration:    int64(time.Millisecond),
			ServiceName: "frontend",
		}
	}
	return rows
}

func oneSpan(trace pcommon.TraceID, span pcommon.SpanID) ptrace.Traces {
	td := ptrace.NewTraces()
	resource := td.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "frontend")
	sp := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	sp.SetTraceID(trace)
	sp.SetSpanID(span)
	sp.SetName("GET /api")
	sp.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	sp.SetEndTimestamp(pcommon.NewTimestampFromTime(now.Add(time.Millisecond)))
	return td
}

func countSpans(traces []ptrace.Traces) int {
	n := 0
	for _, trace := range traces {
		n += trace.SpanCount()
	}
	return n
}
