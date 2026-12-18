// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	driver "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	cql "github.com/jaegertracing/jaeger/internal/storage/cassandra/gocql"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

const (
	// Obvious stand-ins for the attribute values an application may put on a span.
	// They are not credentials.
	spanAttributeValue     = "placeholder-span-attribute"
	resourceAttributeValue = "placeholder-resource-attribute"
	eventAttributeValue    = "placeholder-event-attribute"
	integerAttributeValue  = "8675309012345"
	jsonAttributeValue     = `{"note":"placeholder-json-attribute"}`
	serviceName            = "placeholder-service"
	tagKey                 = "enduser.id"
	operationName          = "placeholder-operation"
)

func TestFailedCassandraWriteDoesNotLogSpanAttributeValues(t *testing.T) {
	traceID := pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	var spanID pcommon.SpanID
	binary.BigEndian.PutUint64(spanID[:], 0x1122334455667788)
	traceIDText := dbmodel.TraceID(traceID).String()
	spanIDText := strconv.FormatInt(int64(binary.BigEndian.Uint64(spanID[:])), 10)
	longAttributeValue := strings.Repeat("x", 250) + "placeholder-long-attribute"

	t.Run("tag index span attribute", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.Attributes().PutStr(tagKey, spanAttributeValue)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failTagIndexContaining(spanAttributeValue), traceIDText, spanIDText, spanAttributeValue, tagKey)
	})

	t.Run("tag index resource attribute", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(resource pcommon.Resource, _ ptrace.Span) {
			resource.Attributes().PutStr(tagKey, resourceAttributeValue)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failTagIndexContaining(resourceAttributeValue), traceIDText, spanIDText, resourceAttributeValue, tagKey)
	})

	t.Run("tag index span event attribute", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			event := span.Events().AppendEmpty()
			event.SetName("login")
			event.SetTimestamp(pcommon.NewTimestampFromTime(time.Unix(1_700_000_000, 0).UTC()))
			event.Attributes().PutStr(tagKey, eventAttributeValue)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failTagIndexContaining(eventAttributeValue), traceIDText, spanIDText, eventAttributeValue, tagKey)
	})

	t.Run("tag index integer attribute", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.Attributes().PutInt(tagKey, 8675309012345)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failTagIndexContaining(integerAttributeValue), traceIDText, spanIDText, integerAttributeValue, tagKey)
	})

	t.Run("span insert logs skipped attribute values", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.Attributes().PutStr("json.attr", jsonAttributeValue)
			span.Attributes().PutStr("long.attr", longAttributeValue)
			span.Attributes().PutStr(tagKey, spanAttributeValue)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO traces"), traceIDText, spanIDText,
			"placeholder-json-attribute", "placeholder-long-attribute", spanAttributeValue, tagKey)
	})

	t.Run("duration index operation name", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.SetName(operationName)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO duration_index"), traceIDText, spanIDText, operationName)
	})

	t.Run("service name insert", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, _ ptrace.Span) {})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO service_names("), traceIDText, spanIDText)
	})

	t.Run("operation name insert", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.SetName(operationName)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO operation_names"), traceIDText, spanIDText, operationName)
	})

	t.Run("service name index", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, _ ptrace.Span) {})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO service_name_index"), traceIDText, spanIDText)
	})

	t.Run("service operation index", func(t *testing.T) {
		td := spanWithAttributes(traceID, spanID, func(_ pcommon.Resource, span ptrace.Span) {
			span.SetName(operationName)
		})
		assertAttributeStaysOutOfErrorLogs(t, td, failStatement("INTO service_operation_index"), traceIDText, spanIDText, operationName)
	})
}

// failTagIndexContaining returns an exec failure only for the tag-index insert
// whose bound arguments include secret. Earlier index writes succeed, so the
// failure is the write that carries the attribute value.
func failTagIndexContaining(secret string) func(stmt string, values []any) error {
	return func(stmt string, values []any) error {
		if strings.Contains(stmt, "INTO tag_index") && argsContain(values, secret) {
			return errStorageRejected
		}
		return nil
	}
}

func failStatement(fragment string) func(stmt string, values []any) error {
	return func(stmt string, _ []any) error {
		if strings.Contains(stmt, fragment) {
			return errStorageRejected
		}
		return nil
	}
}

var errStorageRejected = errors.New("storage backend rejected the write")

func assertAttributeStaysOutOfErrorLogs(
	t *testing.T,
	td ptrace.Traces,
	fail func(stmt string, values []any) error,
	traceIDText string,
	spanIDText string,
	secrets ...string,
) {
	t.Helper()
	session := &execSession{fail: fail}
	logger, logBuffer := testutils.NewLogger()
	writer, err := NewTraceWriter(session, 0, metricstest.NewFactory(0), logger)
	require.NoError(t, err)

	err = writer.WriteTraces(context.Background(), td)
	require.Error(t, err)
	require.ErrorIs(t, err, errStorageRejected)
	failedQuery := strings.Join(session.failedQueries, "\n")
	require.NotEmpty(t, failedQuery, "the storage write that carries the attribute must fail")
	forbidden := append([]string{serviceName}, secrets...)
	for _, secret := range forbidden {
		require.Contains(t, failedQuery, secret,
			"the failed query must be bound to the attribute value; the driver formats bound values into Query.String")
	}

	logged := logBuffer.String()
	require.Contains(t, logged, traceIDText)
	require.Contains(t, logged, spanIDText)
	for _, secret := range forbidden {
		assert.NotContains(t, logged, secret)
		assert.NotContains(t, err.Error(), secret)
	}
	assert.NotContains(t, logged, "values=")
	assert.NotContains(t, err.Error(), "values=")
	assert.NotContains(t, logged, "INTO tag_index")
	assert.NotContains(t, logged, "INTO traces")
	assert.NotContains(t, err.Error(), "INTO tag_index")
	assert.NotContains(t, err.Error(), "INTO traces")
}

func spanWithAttributes(traceID pcommon.TraceID, spanID pcommon.SpanID, mutate func(pcommon.Resource, ptrace.Span)) ptrace.Traces {
	td := ptrace.NewTraces()
	resourceSpans := td.ResourceSpans().AppendEmpty()
	resource := resourceSpans.Resource()
	resource.Attributes().PutStr("service.name", serviceName)
	span := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName("checkout")
	start := time.Unix(1_700_000_000, 0).UTC()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	mutate(resource, span)
	// Same sanitizer the storage exporter applies before the Cassandra writer.
	return sanitizer.Sanitize(td)
}

func argsContain(values []any, secret string) bool {
	for _, value := range values {
		text, ok := value.(string)
		if ok && strings.Contains(text, secret) {
			return true
		}
	}
	return false
}

// execSession is a Cassandra session whose Exec fails on demand. Query text on
// the failure path is the real driver string, produced by CQLQuery.String,
// which delegates to gocql.Query.String (cassandra-gocql-driver v2.1.2).
type execSession struct {
	fail          func(stmt string, values []any) error
	failedQueries []string
}

func (s *execSession) Query(stmt string, values ...any) cassandra.Query {
	return &execQuery{session: s, stmt: stmt, query: newDriverQuery(stmt, values)}
}

func (s *execSession) Close() {}

type execQuery struct {
	session *execSession
	stmt    string
	query   *driver.Query
}

func (q *execQuery) Exec() error {
	err := q.session.fail(q.stmt, q.query.Values())
	if err != nil {
		q.session.failedQueries = append(q.session.failedQueries, q.String())
	}
	return err
}

func (q *execQuery) String() string {
	return cql.WrapCQLQuery(q.query).String()
}

func (q *execQuery) ScanCAS(...any) (bool, error) {
	return false, errors.New("ScanCAS is not used by the span writer")
}

func (q *execQuery) Iter() cassandra.Iterator {
	return nil
}

func (q *execQuery) Bind(values ...any) cassandra.Query {
	return &execQuery{session: q.session, stmt: q.stmt, query: q.query.Bind(values...)}
}

func (q *execQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *execQuery) PageSize(int) cassandra.Query { return q }

func newDriverQuery(stmt string, values []any) *driver.Query {
	query := &driver.Query{}
	setUnexported(query, "stmt", stmt)
	copied := make([]any, len(values))
	copy(copied, values)
	setUnexported(query, "values", copied)
	return query
}

func setUnexported(target any, name string, value any) {
	field := reflect.ValueOf(target).Elem().FieldByName(name)
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}
