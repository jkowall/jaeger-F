// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
)

// ClickHouse GetTraces runs one spans query per id. It must refuse more than
// tracestore.MaxSearchDepth ids before querying, and query each distinct id once.

func TestGetTraces_RejectsOversizedIDListBeforeQuery(t *testing.T) {
	reader, conn := clickHouseLimitReader()
	id := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	n, err := collectCH(reader.GetTraces(context.Background(), repeatCH(id, int(tracestore.MaxSearchDepth)+1)...))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, n)
	require.Empty(t, conn.RecordedQueries, "an oversized id list must not query ClickHouse")
}

func TestGetTraces_QueriesEachDistinctIDOnce(t *testing.T) {
	reader, conn := clickHouseLimitReader()
	first := pcommon.TraceID{1}
	second := pcommon.TraceID{2}
	start := time.Unix(10, 0).UTC()
	params := repeatCHAt(first, 6, start, start.Add(time.Minute))
	params = append(params, repeatCHAt(second, 6, start.Add(time.Second), start.Add(time.Minute))...)

	_, err := collectCH(reader.GetTraces(context.Background(), params...))
	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 2)
	require.Equal(t, first, conn.RecordedArgs[0][0])
	require.Equal(t, second, conn.RecordedArgs[1][0])
}

func TestGetTraces_DuplicateIDsAtTheCapAreOneQuery(t *testing.T) {
	reader, conn := clickHouseLimitReader()
	id := pcommon.TraceID{5}

	_, err := collectCH(reader.GetTraces(context.Background(), repeatCH(id, int(tracestore.MaxSearchDepth))...))
	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 1)
	require.Equal(t, id, conn.RecordedArgs[0][0])
}

func clickHouseLimitReader() (*Reader, *clickhousetest.Driver) {
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"trace_id": {Rows: &clickhousetest.Rows[struct{}]{}},
		},
	}
	return NewReader(conn, NestedLayout{}, testReaderConfig), conn
}

func repeatCH(id pcommon.TraceID, n int) []tracestore.GetTraceParams {
	return repeatCHAt(id, n, time.Time{}, time.Time{})
}

func repeatCHAt(id pcommon.TraceID, n int, start, end time.Time) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, n)
	for i := range params {
		params[i] = tracestore.GetTraceParams{TraceID: id, Start: start, End: end}
	}
	return params
}

func collectCH(seq func(yield func([]ptrace.Traces, error) bool)) (int, error) {
	var n int
	for batch, err := range seq {
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}
