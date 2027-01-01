// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/config"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

// TestSamplingWritesExpireWithinTraceRetention writes a throughput snapshot
// and a probability snapshot through the real Cassandra sampling store and
// requires each INSERT to carry its own time-to-live. Table defaults do not
// cover clusters that already created these tables: schema creation is
// CREATE TABLE IF NOT EXISTS, so a missing TTL on the write leaves the row
// until the cluster is dropped. The bound is the trace-table TTL the
// Cassandra configuration uses when the operator does not set one.
func TestSamplingWritesExpireWithinTraceRetention(t *testing.T) {
	session := &cqlSession{}
	store := New(session, metrics.NullFactory, zap.NewNop())
	traceTTL := config.DefaultConfiguration().Schema.TraceTTL

	err := store.InsertThroughput([]*model.Throughput{{
		Service:       "attacker",
		Operation:     "unique-operation",
		Count:         1,
		Probabilities: map[string]struct{}{"0.5": {}},
	}})
	require.NoError(t, err)

	loaded, err := store.GetThroughput(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.Equal(t, "attacker", loaded[0].Service)
	require.Equal(t, "unique-operation", loaded[0].Operation)

	require.NoError(t, store.InsertProbabilitiesAndQPS(
		"collector",
		model.ServiceOperationProbabilities{"attacker": {"unique-operation": 0.5}},
		model.ServiceOperationQPS{"attacker": {"unique-operation": 1}},
	))

	require.Len(t, session.throughput, 1)
	require.Len(t, session.probabilities, 1)
	assertInsertTTL(t, session.throughput[0].stmt, session.throughput[0].values, traceTTL)
	assertInsertTTL(t, session.probabilities[0].stmt, session.probabilities[0].values, traceTTL)
}

func assertInsertTTL(t *testing.T, stmt string, args []any, traceTTL time.Duration) {
	t.Helper()
	ttl, ok := insertTTLSeconds(stmt, args)
	require.Truef(t, ok, "insert does not set a TTL: %s", stmt)
	require.Positivef(t, ttl, "insert TTL is not positive: %s", stmt)
	require.LessOrEqualf(t, time.Duration(ttl)*time.Second, traceTTL, "insert outlives trace data: %s", stmt)
}

var (
	ttlLiteral = regexp.MustCompile(`(?i)using\s+ttl\s+(\d+)`)
	ttlBind    = regexp.MustCompile(`(?i)using\s+ttl\s+\?`)
)

func insertTTLSeconds(stmt string, args []any) (int, bool) {
	if match := ttlLiteral.FindStringSubmatch(stmt); match != nil {
		ttl, err := strconv.Atoi(match[1])
		if err != nil {
			return 0, false
		}
		return ttl, true
	}
	loc := ttlBind.FindStringIndex(stmt)
	if loc == nil {
		return 0, false
	}
	idx := strings.Count(stmt[:loc[0]], "?")
	if idx >= len(args) {
		return 0, false
	}
	return asInt(args[idx])
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

// cqlSession records the writes the sampling store executes and returns them
// from the store's own reads. It applies no retention of its own: a row is
// returned for as long as the executed statement left it stored.
type cqlSession struct {
	throughput    []cqlRow
	probabilities []cqlRow
}

type cqlRow struct {
	stmt   string
	values []any
}

func (s *cqlSession) Query(stmt string, values ...any) cassandra.Query {
	return &cqlQuery{session: s, stmt: stmt, values: append([]any(nil), values...)}
}

func (*cqlSession) Close() {}

type cqlQuery struct {
	session *cqlSession
	stmt    string
	values  []any
}

func (q *cqlQuery) Exec() error {
	row := cqlRow{stmt: q.stmt, values: q.values}
	switch {
	case containsAll(q.stmt, "INSERT", "operation_throughput"):
		q.session.throughput = append(q.session.throughput, row)
	case containsAll(q.stmt, "INSERT", "sampling_probabilities"):
		q.session.probabilities = append(q.session.probabilities, row)
	}
	return nil
}

func (q *cqlQuery) String() string { return q.stmt }

func (*cqlQuery) ScanCAS(_ ...any) (bool, error) { return true, nil }

func (q *cqlQuery) Iter() cassandra.Iterator {
	switch {
	case containsAll(q.stmt, "SELECT", "operation_throughput"):
		return &cqlIter{payloads: payloadsInWindow(q.session.throughput, q.values)}
	case containsAll(q.stmt, "SELECT", "sampling_probabilities"):
		if n := len(q.session.probabilities); n > 0 {
			payload, _ := q.session.probabilities[n-1].values[len(q.session.probabilities[n-1].values)-1].(string)
			return &cqlIter{payloads: []string{payload}}
		}
	}
	return &cqlIter{}
}

func (q *cqlQuery) Bind(v ...any) cassandra.Query {
	q.values = append([]any(nil), v...)
	return q
}

func (q *cqlQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *cqlQuery) PageSize(int) cassandra.Query { return q }

type cqlIter struct {
	payloads []string
	idx      int
}

func (it *cqlIter) Scan(dest ...any) bool {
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

func (*cqlIter) Close() error { return nil }

func payloadsInWindow(rows []cqlRow, bounds []any) []string {
	if len(bounds) < 2 {
		return nil
	}
	start, startOK := bounds[0].(gocql.UUID)
	end, endOK := bounds[1].(gocql.UUID)
	if !startOK || !endOK {
		return nil
	}
	var out []string
	for _, row := range rows {
		ts, payload, ok := throughputArgs(row.values)
		if !ok {
			continue
		}
		written := ts.Time()
		if written.After(start.Time()) && !written.After(end.Time()) {
			out = append(out, payload)
		}
	}
	return out
}

func throughputArgs(values []any) (gocql.UUID, string, bool) {
	if len(values) < 3 {
		return gocql.UUID{}, "", false
	}
	ts, ok := values[1].(gocql.UUID)
	if !ok {
		return gocql.UUID{}, "", false
	}
	payload, ok := values[2].(string)
	if !ok {
		return gocql.UUID{}, "", false
	}
	return ts, payload, true
}

func containsAll(stmt string, parts ...string) bool {
	upper := strings.ToUpper(stmt)
	for _, part := range parts {
		if !strings.Contains(upper, strings.ToUpper(part)) {
			return false
		}
	}
	return true
}
