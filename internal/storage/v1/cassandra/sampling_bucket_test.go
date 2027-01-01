// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package cassandra

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	cassession "github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

// TestCreateSamplingStoreRetainsAtMostMaxBuckets is the bucket count the
// remote-sampling extension passes into CreateSamplingStore. The store must
// not hand back more throughput snapshots than that count: each snapshot is
// the set of service and operation names seen in one interval, and the
// leader loads every snapshot it gets back into memory.
func TestCreateSamplingStoreRetainsAtMostMaxBuckets(t *testing.T) {
	const maxBuckets = 2
	session := &bucketSession{}
	factory := NewFactory()
	factory.session = session
	factory.metricsFactory = metrics.NullFactory
	factory.logger = zap.NewNop()

	store, err := factory.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	const written = maxBuckets + 3
	for i := range written {
		require.NoError(t, store.InsertThroughput([]*model.Throughput{{
			Service:       "svc",
			Operation:     fmt.Sprintf("bucket-%d", i),
			Count:         1,
			Probabilities: map[string]struct{}{},
		}}))
	}

	got, err := store.GetThroughput(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.LessOrEqual(t, len(got), maxBuckets)
	require.NotEmpty(t, got)
}

// bucketSession stores throughput rows the sampling store writes and returns
// them from its read. DELETE and LIMIT are applied so a fix can drop or
// page snapshots in CQL; the session does not impose a bucket limit itself.
type bucketSession struct {
	rows []bucketRow
}

type bucketRow struct {
	ts      gocql.UUID
	payload string
}

func (s *bucketSession) Query(stmt string, values ...any) cassession.Query {
	return &bucketQuery{session: s, stmt: stmt, values: append([]any(nil), values...)}
}

func (*bucketSession) Close() {}

type bucketQuery struct {
	session *bucketSession
	stmt    string
	values  []any
}

func (q *bucketQuery) Exec() error {
	upper := strings.ToUpper(q.stmt)
	switch {
	case strings.Contains(upper, "DELETE") && strings.Contains(upper, "OPERATION_THROUGHPUT"):
		q.session.deleteThroughput(q.values)
	case strings.Contains(upper, "INSERT") && strings.Contains(upper, "OPERATION_THROUGHPUT"):
		if ts, payload, ok := throughputValues(q.values); ok {
			q.session.rows = append(q.session.rows, bucketRow{ts: ts, payload: payload})
		}
	}
	return nil
}

func (q *bucketQuery) String() string { return q.stmt }

func (*bucketQuery) ScanCAS(_ ...any) (bool, error) { return true, nil }

func (q *bucketQuery) Iter() cassession.Iterator {
	upper := strings.ToUpper(q.stmt)
	if !strings.Contains(upper, "SELECT") || !strings.Contains(upper, "OPERATION_THROUGHPUT") {
		return &bucketIter{}
	}
	payloads := q.session.payloadsInWindow(q.values)
	if limit, ok := selectLimit(q.stmt); ok && limit < len(payloads) {
		payloads = payloads[:limit]
	}
	return &bucketIter{payloads: payloads}
}

func (q *bucketQuery) Bind(v ...any) cassession.Query {
	q.values = append([]any(nil), v...)
	return q
}

func (q *bucketQuery) Consistency(cassession.Consistency) cassession.Query { return q }

func (q *bucketQuery) PageSize(int) cassession.Query { return q }

type bucketIter struct {
	payloads []string
	idx      int
}

func (it *bucketIter) Scan(dest ...any) bool {
	if it.idx >= len(it.payloads) {
		return false
	}
	if len(dest) > 0 {
		if ptr, ok := dest[0].(*string); ok {
			*ptr = it.payloads[it.idx]
		}
	}
	it.idx++
	return true
}

func (*bucketIter) Close() error { return nil }

func (s *bucketSession) deleteThroughput(values []any) {
	var cutoff time.Time
	var hasCutoff bool
	for _, value := range values {
		id, ok := value.(gocql.UUID)
		if !ok {
			continue
		}
		if !hasCutoff || id.Time().After(cutoff) {
			cutoff = id.Time()
			hasCutoff = true
		}
	}
	if !hasCutoff {
		s.rows = nil
		return
	}
	kept := s.rows[:0]
	for _, row := range s.rows {
		if row.ts.Time().Before(cutoff) {
			continue
		}
		kept = append(kept, row)
	}
	s.rows = kept
}

func (s *bucketSession) payloadsInWindow(bounds []any) []string {
	if len(bounds) < 2 {
		return nil
	}
	start, startOK := bounds[0].(gocql.UUID)
	end, endOK := bounds[1].(gocql.UUID)
	if !startOK || !endOK {
		return nil
	}
	var out []string
	for _, row := range s.rows {
		written := row.ts.Time()
		if written.After(start.Time()) && !written.After(end.Time()) {
			out = append(out, row.payload)
		}
	}
	return out
}

func throughputValues(values []any) (gocql.UUID, string, bool) {
	if len(values) < 3 {
		return gocql.UUID{}, "", false
	}
	ts, ok := values[1].(gocql.UUID)
	if !ok {
		return gocql.UUID{}, "", false
	}
	payload, ok := values[2].(string)
	return ts, payload, ok
}

var limitPattern = regexp.MustCompile(`(?i)\blimit\s+(\d+)`)

func selectLimit(stmt string) (int, bool) {
	match := limitPattern.FindStringSubmatch(stmt)
	if match == nil {
		return 0, false
	}
	n, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false
	}
	return n, true
}
