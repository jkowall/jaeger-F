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

	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
)

const (
	// maxFutureSkew is how far ahead of the writer a stored span start may sit.
	// A later start becomes its own partition, and a TTL of start_time plus an
	// interval keeps that partition until the future date.
	maxFutureSkew = 24 * time.Hour
	// maxPastAge is the oldest start time that may be stored. One year of daily
	// partitions stays under the count at which ClickHouse inserts and queries
	// degrade and then reject further inserts.
	maxPastAge = 366 * 24 * time.Hour
	// maxDistinctDays is the most calendar days one accepted batch may cover.
	// One request per day still cannot exceed maxPastAge plus maxFutureSkew.
	maxDistinctDays = 8
)

func TestWriteTraces_RejectsUnboundedStartTime(t *testing.T) {
	now := time.Now().UTC()
	farFuture := time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)
	farPast := time.Date(1900, 6, 1, 0, 0, 0, 0, time.UTC)
	beyondPast := now.Add(-(maxPastAge + 48*time.Hour))

	manyFutureDays := make([]time.Time, 40)
	for i := range manyFutureDays {
		manyFutureDays[i] = now.Add(48*time.Hour + time.Duration(i)*24*time.Hour)
	}
	manyPastDays := make([]time.Time, 20)
	for i := range manyPastDays {
		manyPastDays[i] = now.Add(-time.Duration(i+1) * 24 * time.Hour)
	}
	mixed := []time.Time{now.Add(-time.Hour), farFuture, farPast}

	cases := []struct {
		name   string
		starts []time.Time
	}{
		{name: "far future", starts: []time.Time{farFuture}},
		{name: "far past", starts: []time.Time{farPast}},
		{name: "older than the past window", starts: []time.Time{beyondPast}},
		{name: "many future days in one batch", starts: manyFutureDays},
		{name: "many days inside the past window", starts: manyPastDays},
		{name: "mixed recent and unbounded", starts: mixed},
	}

	layouts := []struct {
		name   string
		layout AttributeLayout
	}{
		{name: "nested", layout: NestedLayout{}},
		{name: "map", layout: MapLayout{}},
	}

	for _, layout := range layouts {
		t.Run(layout.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					batch := &clickhousetest.Batch{}
					conn := &clickhousetest.Driver{
						BatchResponses: map[string]*clickhousetest.BatchResponse{
							"INSERT INTO spans": {Batch: batch},
						},
					}
					err := NewWriter(conn, layout.layout).WriteTraces(context.Background(), tracesAt(tc.starts...))
					requireBoundedStartTimes(t, err, batch, layout.layout.insertSpanSQL(), now)
				})
			}
		})
	}
}

func TestWriteTraces_PreservesRecentStartTime(t *testing.T) {
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	for _, layout := range []AttributeLayout{NestedLayout{}, MapLayout{}} {
		batch := &clickhousetest.Batch{}
		conn := &clickhousetest.Driver{
			BatchResponses: map[string]*clickhousetest.BatchResponse{
				"INSERT INTO spans": {Batch: batch},
			},
		}
		err := NewWriter(conn, layout).WriteTraces(context.Background(), tracesAt(start))
		require.NoError(t, err)
		require.True(t, batch.SendCalled)
		got := appendedStartTimes(t, layout.insertSpanSQL(), batch.Appended)
		require.Len(t, got, 1)
		require.WithinDuration(t, start, got[0], time.Second)
	}
}

// requireBoundedStartTimes fails while a start time outside the retention
// window is inserted, and while a batch that covers more than a few days is
// inserted. A refusal must not append or send any row.
func requireBoundedStartTimes(t *testing.T, err error, batch *clickhousetest.Batch, insertSQL string, now time.Time) {
	t.Helper()
	if err != nil {
		require.False(t, batch.SendCalled, "refusing a batch must not send it")
		require.Empty(t, batch.Appended, "refusing a batch must not append a row first")
		return
	}
	starts := appendedStartTimes(t, insertSQL, batch.Appended)
	earliest := now.Add(-maxPastAge)
	latest := now.Add(maxFutureSkew)
	days := map[string]struct{}{}
	for _, start := range starts {
		start = start.UTC()
		require.False(t, start.Before(earliest), "stored start %s is before %s", start, earliest)
		require.False(t, start.After(latest), "stored start %s is after %s", start, latest)
		days[start.Format("2006-01-02")] = struct{}{}
	}
	require.LessOrEqual(t, len(days), maxDistinctDays)
}

func appendedStartTimes(t *testing.T, insertSQL string, rows [][]any) []time.Time {
	t.Helper()
	starts := make([]time.Time, 0, len(rows))
	for _, values := range rows {
		row := valuesByColumn(t, insertSQL, values)
		start, ok := row["start_time"].(time.Time)
		require.True(t, ok, "start_time column is %T", row["start_time"])
		starts = append(starts, start)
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
