// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storageexporter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
)

func TestTraceWriter_RejectsUnboundedStartTime(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name   string
		starts []time.Time
	}{
		{name: "far future", starts: []time.Time{time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)}},
		{name: "far past", starts: []time.Time{time.Date(1900, 6, 1, 0, 0, 0, 0, time.UTC)}},
		{name: "many future days", starts: futureDays(now, 40)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			batch := &clickhousetest.Batch{}
			conn := &clickhousetest.Driver{
				BatchResponses: map[string]*clickhousetest.BatchResponse{
					"INSERT INTO spans": {Batch: batch},
				},
			}
			writer := NewTraceWriter(&Config{}, component.TelemetrySettings{Logger: zap.NewNop()})
			writer.storage = chtracestore.NewWriter(conn, chtracestore.NestedLayout{})

			err := writer.WriteTraces(context.Background(), tracesAt(tc.starts...))
			if err != nil {
				require.False(t, batch.SendCalled, "refusing a batch must not send it")
				require.Empty(t, batch.Appended, "refusing a batch must not append a row first")
				return
			}
			require.NotEmpty(t, conn.RecordedQueries)
			for _, start := range startTimes(t, conn.RecordedQueries[0], batch.Appended) {
				start = start.UTC()
				require.False(t, start.Before(now.Add(-366*24*time.Hour)), "stored start %s", start)
				require.False(t, start.After(now.Add(24*time.Hour)), "stored start %s", start)
			}
		})
	}
}

func futureDays(now time.Time, n int) []time.Time {
	starts := make([]time.Time, n)
	for i := range starts {
		starts[i] = now.Add(48*time.Hour + time.Duration(i)*24*time.Hour)
	}
	return starts
}

func tracesAt(starts ...time.Time) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	for i, start := range starts {
		span := ss.Spans().AppendEmpty()
		span.SetName("op")
		var traceID pcommon.TraceID
		var spanID pcommon.SpanID
		traceID[0] = byte(i + 1)
		traceID[15] = 0xab
		spanID[0] = byte(i + 1)
		spanID[7] = 0xcd
		span.SetTraceID(traceID)
		span.SetSpanID(spanID)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}
	return td
}

func startTimes(t *testing.T, insertSQL string, rows [][]any) []time.Time {
	t.Helper()
	_, after, ok := strings.Cut(insertSQL, "spans (")
	require.True(t, ok)
	columnList, _, ok := strings.Cut(after, ")")
	require.True(t, ok)
	columns := strings.Split(columnList, ",")
	index := -1
	for i, column := range columns {
		if strings.TrimSpace(column) == "start_time" {
			index = i
			break
		}
	}
	require.NotEqual(t, -1, index)
	starts := make([]time.Time, 0, len(rows))
	for _, values := range rows {
		require.Greater(t, len(values), index)
		start, ok := values[index].(time.Time)
		require.True(t, ok, "start_time is %T", values[index])
		starts = append(starts, start)
	}
	return starts
}
