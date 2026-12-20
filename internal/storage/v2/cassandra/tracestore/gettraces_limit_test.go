// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	cassdbmodel "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// The v2 Cassandra reader must refuse more than tracestore.MaxSearchDepth ids before it
// queries, and it must query the traces table once per distinct id. SpanReader.GetTrace
// runs one `SELECT ... FROM traces WHERE trace_id = ?` per call, so the query count is
// the number of times that statement runs.

func TestGetTraces_RejectsOversizedIDListBeforeQuery(t *testing.T) {
	reader, session := cassandraReader(t)
	id := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	session.traceQueries = nil

	n, err := collectCassTraces(reader.GetTraces(context.Background(), repeatCassID(id, int(tracestore.MaxSearchDepth)+1, time.Time{}, time.Time{})...))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, n, "no trace is yielded before the request is refused")
	require.Empty(t, session.traceQueries, "an oversized id list must not query the traces table")
}

func TestGetTraces_QueriesEachDistinctIDOnce(t *testing.T) {
	reader, session := cassandraReader(t)
	first := pcommon.TraceID{1}
	second := pcommon.TraceID{2}
	start := time.Unix(10, 0).UTC()
	end := start.Add(time.Minute)
	params := repeatCassID(first, 15, start, end)
	params = append(params, repeatCassID(second, 15, start.Add(time.Second), end.Add(time.Second))...)
	session.traceQueries = nil

	_, err := collectCassTraces(reader.GetTraces(context.Background(), params...))
	require.NoError(t, err)
	require.Len(t, session.traceQueries, 2)
	require.Equal(t, cassdbmodel.TraceID(first), session.traceQueries[0])
	require.Equal(t, cassdbmodel.TraceID(second), session.traceQueries[1])
}

func TestGetTraces_DuplicateIDsAtTheCapAreOneQuery(t *testing.T) {
	reader, session := cassandraReader(t)
	id := pcommon.TraceID{9}
	session.traceQueries = nil

	_, err := collectCassTraces(reader.GetTraces(context.Background(), repeatCassID(id, int(tracestore.MaxSearchDepth), time.Unix(1, 0), time.Unix(2, 0))...))
	require.NoError(t, err)
	require.Len(t, session.traceQueries, 1)
	require.Equal(t, cassdbmodel.TraceID(id), session.traceQueries[0])
}

func cassandraReader(t *testing.T) (*TraceReader, *recordingSession) {
	t.Helper()
	session := &recordingSession{}
	spanReader, err := spanstore.NewSpanReader(session, metrics.NullFactory, zap.NewNop(), noop.NewTracerProvider().Tracer("test"))
	require.NoError(t, err)
	return NewTraceReader(spanReader), session
}

func repeatCassID(id pcommon.TraceID, n int, start, end time.Time) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, n)
	for i := range params {
		params[i] = tracestore.GetTraceParams{TraceID: id, Start: start, End: end}
	}
	return params
}

func collectCassTraces(seq func(yield func([]ptrace.Traces, error) bool)) (int, error) {
	var n int
	for batch, err := range seq {
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}

// recordingSession is the Cassandra session the product wraps. Query records every
// statement. Exec succeeds so SpanReader can check its schema table on construction.
type recordingSession struct {
	traceQueries []cassdbmodel.TraceID
}

func (s *recordingSession) Query(stmt string, values ...any) cassandra.Query {
	if strings.Contains(stmt, "FROM traces") {
		var id cassdbmodel.TraceID
		if len(values) > 0 {
			id, _ = values[0].(cassdbmodel.TraceID)
		}
		s.traceQueries = append(s.traceQueries, id)
	}
	return recordingQuery{}
}

func (*recordingSession) Close() {}

type recordingQuery struct{}

func (recordingQuery) Exec() error                  { return nil }
func (recordingQuery) String() string               { return "" }
func (recordingQuery) ScanCAS(...any) (bool, error) { return false, nil }
func (recordingQuery) Iter() cassandra.Iterator     { return recordingIter{} }
func (recordingQuery) Bind(...any) cassandra.Query  { return recordingQuery{} }
func (recordingQuery) Consistency(cassandra.Consistency) cassandra.Query {
	return recordingQuery{}
}
func (recordingQuery) PageSize(int) cassandra.Query { return recordingQuery{} }

type recordingIter struct{}

func (recordingIter) Scan(...any) bool { return false }
func (recordingIter) Close() error     { return nil }
