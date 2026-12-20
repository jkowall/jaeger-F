// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package cassandra

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	cassession "github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	v1cassandra "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
)

// TestCreateSamplingStoreRetainsAtMostMaxBuckets covers the v2 factory, which
// is the factory the storage extension returns for a Cassandra backend. It
// delegates to the v1 factory, passing the same bucket count the
// remote-sampling extension supplied.
func TestCreateSamplingStoreRetainsAtMostMaxBuckets(t *testing.T) {
	const maxBuckets = 2
	session := &delegatingSession{rows: &v1Rows{}}
	v1 := v1cassandra.NewFactory()
	setUnexported(v1, "session", cassession.Session(session))
	setUnexported(v1, "metricsFactory", metrics.NullFactory)
	setUnexported(v1, "logger", zap.NewNop())

	factory := &Factory{v1Factory: v1, metricsFactory: metrics.NullFactory, logger: zap.NewNop()}
	store, err := factory.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	for i := range maxBuckets + 3 {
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

func setUnexported(target any, name string, value any) {
	field := reflect.ValueOf(target).Elem().FieldByName(name)
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}

// delegatingSession forwards to the v1 factory's store. The bucket assertion
// is on the store the v2 factory returned, so this session keeps every row
// the store writes and returns every row the store reads. Retention has to
// come from the store.
type delegatingSession struct {
	rows *v1Rows
}

type v1Rows struct {
	payloads []string
}

func (s *delegatingSession) Query(stmt string, values ...any) cassession.Query {
	return &delegatingQuery{session: s, stmt: stmt, values: append([]any(nil), values...)}
}

func (*delegatingSession) Close() {}

type delegatingQuery struct {
	session *delegatingSession
	stmt    string
	values  []any
}

func (q *delegatingQuery) Exec() error {
	upper := stringsToUpper(q.stmt)
	if stringsContains(upper, "INSERT") && stringsContains(upper, "OPERATION_THROUGHPUT") && len(q.values) >= 3 {
		if payload, ok := q.values[2].(string); ok {
			q.session.rows.payloads = append(q.session.rows.payloads, payload)
		}
	}
	if stringsContains(upper, "DELETE") && stringsContains(upper, "OPERATION_THROUGHPUT") {
		q.session.rows.payloads = nil
	}
	return nil
}

func (q *delegatingQuery) String() string { return q.stmt }

func (*delegatingQuery) ScanCAS(_ ...any) (bool, error) { return true, nil }

func (q *delegatingQuery) Iter() cassession.Iterator {
	upper := stringsToUpper(q.stmt)
	if stringsContains(upper, "SELECT") && stringsContains(upper, "OPERATION_THROUGHPUT") {
		payloads := append([]string(nil), q.session.rows.payloads...)
		if limit, ok := selectLimit(q.stmt); ok && limit < len(payloads) {
			payloads = payloads[:limit]
		}
		return &delegatingIter{payloads: payloads}
	}
	return &delegatingIter{}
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

func (q *delegatingQuery) Bind(v ...any) cassession.Query {
	q.values = append([]any(nil), v...)
	return q
}

func (q *delegatingQuery) Consistency(cassession.Consistency) cassession.Query { return q }

func (q *delegatingQuery) PageSize(int) cassession.Query { return q }

type delegatingIter struct {
	payloads []string
	idx      int
}

func (it *delegatingIter) Scan(dest ...any) bool {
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

func (*delegatingIter) Close() error { return nil }

func stringsToUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func stringsContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
