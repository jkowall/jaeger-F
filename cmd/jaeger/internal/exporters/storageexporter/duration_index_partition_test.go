// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package storageexporter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casscfg "github.com/jaegertracing/jaeger/internal/storage/cassandra/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/schema"
	cstracestore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// maxDurationIndexSkew is the furthest a duration-index partition may sit from
// the collector clock. Jaeger's default trace TTL is 48h, so a year already
// covers late spans and clock skew. Hours the sender stamps outside this
// window must not become their own partitions.
const maxDurationIndexSkew = 366 * 24 * time.Hour

// TestDurationIndexPartitionsFollowCollectorClock writes spans through the
// storage exporter and the Cassandra trace writer. Spans stamped on the
// collector clock are indexed. Spans stamped in other centuries must not each
// create a duration-index partition that lives for the table TTL measured from
// the insert.
func TestDurationIndexPartitionsFollowCollectorClock(t *testing.T) {
	session := newRecordingSession()
	schemaCfg := casscfg.DefaultConfiguration().Schema
	schemaCfg.Keyspace = "jaeger_v1_test"
	schemaCfg.TraceTTL = 48 * time.Hour
	require.NoError(t, schema.NewSchemaCreator(session, schemaCfg).CreateSchemaIfNotPresent())

	var durationDDL string
	for _, q := range session.snapshot() {
		if strings.Contains(q.stmt, "duration_index") && strings.Contains(q.stmt, "CREATE TABLE") {
			durationDDL = q.stmt
		}
	}
	require.NotEmpty(t, durationDDL, "schema creator did not emit a duration_index table")
	require.Contains(t, durationDDL, "default_time_to_live = 172800")

	session.reset()

	logger := zap.NewNop()
	store, err := cstracestore.NewTraceWriter(session, 0, metricstest.NewFactory(0), logger)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, store.Close())
	})

	now := time.Now().UTC().Truncate(time.Hour)
	past := time.Date(1971, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	const hoursPerSide = 24
	attackerHours := make([]time.Time, 0, hoursPerSide*2)
	for i := range hoursPerSide {
		attackerHours = append(attackerHours,
			past.Add(time.Duration(i)*time.Hour),
			future.Add(time.Duration(i)*time.Hour),
		)
	}

	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "checkout")
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	addSpan(spans, now, "place-order")
	for i, start := range attackerHours {
		addSpan(spans, start, "place-order")
		if i%2 == 0 {
			spans.At(spans.Len() - 1).SetName("charge")
		}
	}

	writer := &TraceWriter{
		logger:         logger,
		storage:        store,
		sanitizer:      sanitizer.Sanitize,
		tenancyManager: tenancy.NewManager(&tenancy.Options{}),
	}
	require.NoError(t, writer.WriteTraces(context.Background(), traces))

	buckets := map[time.Time]struct{}{}
	indexedCurrent := false
	for _, q := range session.snapshot() {
		if !strings.Contains(q.stmt, "duration_index") || strings.Contains(q.stmt, "CREATE TABLE") {
			continue
		}
		for _, arg := range q.args {
			bucket, ok := arg.(time.Time)
			if !ok {
				continue
			}
			bucket = bucket.UTC()
			buckets[bucket] = struct{}{}
			if bucket.Sub(now).Abs() <= time.Hour {
				indexedCurrent = true
			}
		}
	}

	require.True(t, indexedCurrent, "a span stamped at the collector clock must still be written to duration_index")
	for bucket := range buckets {
		delta := bucket.Sub(now).Abs()
		require.LessOrEqualf(t, delta, maxDurationIndexSkew,
			"duration_index partition bucket %s is taken from the sender's start time", bucket.Format(time.RFC3339))
	}
	require.Less(t, len(buckets), len(attackerHours),
		"duration_index created a partition for every hour the sender stamped")
}

func addSpan(spans ptrace.SpanSlice, start time.Time, name string) {
	span := spans.AppendEmpty()
	span.SetName(name)
	var traceID [16]byte
	var spanID [8]byte
	n := uint64(spans.Len())
	traceID[15] = byte(n)
	traceID[14] = byte(n >> 8)
	spanID[7] = byte(n)
	spanID[6] = byte(n >> 8)
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
}

type recordedQuery struct {
	stmt string
	args []any
}

// recordingSession is a Cassandra session that stores the statement and the
// values the writer bound. Table-existence probes succeed only for the
// current operation-names table so the writer can be constructed.
type recordingSession struct {
	queries []recordedQuery
}

func newRecordingSession() *recordingSession {
	return &recordingSession{}
}

func (s *recordingSession) Query(stmt string, values ...any) cassandra.Query {
	return &recordingQuery{session: s, stmt: stmt, args: append([]any{}, values...)}
}

func (s *recordingSession) Close() {}

func (s *recordingSession) record(stmt string, args []any) {
	s.queries = append(s.queries, recordedQuery{stmt: stmt, args: append([]any{}, args...)})
}

func (s *recordingSession) snapshot() []recordedQuery {
	out := make([]recordedQuery, len(s.queries))
	copy(out, s.queries)
	return out
}

func (s *recordingSession) reset() {
	s.queries = nil
}

type recordingQuery struct {
	session *recordingSession
	stmt    string
	args    []any
}

func (q *recordingQuery) Exec() error {
	if strings.Contains(q.stmt, "SELECT * from") {
		if strings.Contains(q.stmt, "operation_names_v2") {
			return nil
		}
		return errors.New("table does not exist")
	}
	q.session.record(q.stmt, q.args)
	return nil
}

func (q *recordingQuery) String() string { return q.stmt }

func (*recordingQuery) ScanCAS(...any) (bool, error) { return false, nil }

func (*recordingQuery) Iter() cassandra.Iterator { return nopIterator{} }

func (q *recordingQuery) Bind(v ...any) cassandra.Query {
	q.args = append([]any{}, v...)
	return q
}

func (q *recordingQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *recordingQuery) PageSize(int) cassandra.Query { return q }

type nopIterator struct{}

func (nopIterator) Scan(...any) bool { return false }

func (nopIterator) Close() error { return nil }
