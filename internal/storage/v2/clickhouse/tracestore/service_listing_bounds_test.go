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

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// Bounds the services listing must enforce. A single response that keeps every
// stored name, or a name longer than this, is what exhausts the query process.
const (
	maxStoredNameBytes = 8192
	maxListedRows      = 10000
)

func TestWriteTracesBoundsAttackerServiceAndOperationNames(t *testing.T) {
	oversized := strings.Repeat("A", maxStoredNameBytes+1)
	traces := otlpTraces(t, oversized, oversized)
	traces = sanitizer.Sanitize(traces)

	for _, layout := range []AttributeLayout{NestedLayout{}, MapLayout{}} {
		t.Run(layout.Name(), func(t *testing.T) {
			batch := &clickhousetest.Batch{}
			conn := &clickhousetest.Driver{
				BatchResponses: map[string]*clickhousetest.BatchResponse{
					"INSERT INTO spans": {Batch: batch},
				},
			}
			err := NewWriter(conn, layout).WriteTraces(context.Background(), traces)
			if err != nil {
				return
			}
			require.NotEmpty(t, batch.Appended)
			row := valuesByColumn(t, layout.insertSpanSQL(), batch.Appended[0])
			serviceName, ok := row["service_name"].(string)
			require.True(t, ok)
			operationName, ok := row["name"].(string)
			require.True(t, ok)
			require.LessOrEqual(t, len(serviceName), maxStoredNameBytes)
			require.LessOrEqual(t, len(operationName), maxStoredNameBytes)
			require.NotEqual(t, oversized, serviceName)
			require.NotEqual(t, oversized, operationName)
		})
	}
}

func TestWriteTracesKeepsOrdinaryServiceName(t *testing.T) {
	const serviceName = "frontend"
	const operationName = "GET /api"
	traces := sanitizer.Sanitize(otlpTraces(t, serviceName, operationName))
	batch := &clickhousetest.Batch{}
	conn := &clickhousetest.Driver{
		BatchResponses: map[string]*clickhousetest.BatchResponse{
			"INSERT INTO spans": {Batch: batch},
		},
	}
	require.NoError(t, NewWriter(conn, NestedLayout{}).WriteTraces(context.Background(), traces))
	require.Len(t, batch.Appended, 1)
	row := valuesByColumn(t, NestedLayout{}.insertSpanSQL(), batch.Appended[0])
	require.Equal(t, serviceName, row["service_name"])
	require.Equal(t, operationName, row["name"])
}

func TestGetServicesDoesNotMaterializeUnboundedNames(t *testing.T) {
	rows := newNameRows(maxListedRows + 1)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"FROM services": {Rows: rows},
		},
	}
	reader := NewReader(conn, NestedLayout{}, testReaderConfig)
	services, err := reader.GetServices(context.Background())
	require.Len(t, conn.RecordedQueries, 1)
	assertBoundedRead(t, conn.RecordedQueries[0], conn.RecordedArgs[0], rows.scans, len(services), err)
}

func TestGetServicesReturnsOrdinaryNames(t *testing.T) {
	rows := newNameRows(3)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"FROM services": {Rows: rows},
		},
	}
	reader := NewReader(conn, NestedLayout{}, testReaderConfig)
	services, err := reader.GetServices(context.Background())
	require.NoError(t, err)
	require.Equal(t, rows.names, services)
}

func TestGetOperationsDoesNotMaterializeUnboundedNames(t *testing.T) {
	tests := []struct {
		name  string
		query tracestore.OperationQueryParams
		key   string
	}{
		{
			name:  "all kinds",
			query: tracestore.OperationQueryParams{ServiceName: "frontend"},
			key:   "FROM operations",
		},
		{
			name: "one kind",
			query: tracestore.OperationQueryParams{
				ServiceName: "frontend",
				SpanKind:    "server",
			},
			key: "span_kind = ?",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows := newNameRows(maxListedRows + 1)
			conn := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					test.key: {Rows: rows},
				},
			}
			reader := NewReader(conn, NestedLayout{}, testReaderConfig)
			operations, err := reader.GetOperations(context.Background(), test.query)
			require.Len(t, conn.RecordedQueries, 1)
			assertBoundedRead(t, conn.RecordedQueries[0], conn.RecordedArgs[0], rows.scans, len(operations), err)
		})
	}
}

func TestGetOperationsReturnsOrdinaryNames(t *testing.T) {
	rows := newNameRows(2)
	conn := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"FROM operations": {Rows: rows},
		},
	}
	reader := NewReader(conn, NestedLayout{}, testReaderConfig)
	operations, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: "frontend",
	})
	require.NoError(t, err)
	require.Len(t, operations, len(rows.names))
	for i, name := range rows.names {
		require.Equal(t, name, operations[i].Name)
	}
}

// otlpTraces is one span as the OTLP receiver hands it to the pipeline.
// MarshalJSON and UnmarshalJSON are the HTTP JSON codec the receiver uses.
func otlpTraces(t *testing.T, serviceName, spanName string) ptrace.Traces {
	t.Helper()
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", serviceName)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(spanName)
	var traceID pcommon.TraceID
	traceID[15] = 1
	var spanID pcommon.SpanID
	spanID[7] = 1
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetStartTimestamp(1)
	span.SetEndTimestamp(2)

	req := ptraceotlp.NewExportRequest()
	td.CopyTo(req.Traces())
	body, err := req.MarshalJSON()
	require.NoError(t, err)
	decoded := ptraceotlp.NewExportRequest()
	require.NoError(t, decoded.UnmarshalJSON(body))
	got, ok := decoded.Traces().ResourceSpans().At(0).Resource().Attributes().Get("service.name")
	require.True(t, ok)
	require.Equal(t, serviceName, got.Str())
	return decoded.Traces()
}

// nameRows is the services or operations result. scans counts rows the reader
// copies into its result, which is the allocation the listing must bound.
type nameRows struct {
	driver.Rows
	names []string
	index int
	scans int
}

func newNameRows(n int) *nameRows {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("service-%d", i)
	}
	return &nameRows{names: names}
}

func (r *nameRows) Next() bool {
	if r.index >= len(r.names) {
		return false
	}
	r.index++
	return true
}

func (r *nameRows) ScanStruct(dest any) error {
	r.scans++
	switch row := dest.(type) {
	case *dbmodel.Service:
		row.Name = r.names[r.index-1]
	case *dbmodel.Operation:
		row.Name = r.names[r.index-1]
		row.SpanKind = "server"
	default:
		return fmt.Errorf("unexpected scan dest %T", dest)
	}
	return nil
}

func (r *nameRows) Err() error { return nil }

func (*nameRows) Close() error { return nil }

func (r *nameRows) Reset() { r.index = 0 }

var limitClause = regexp.MustCompile(`(?i)\bLIMIT\s+(\d+|\?)`)

func assertBoundedRead(t *testing.T, query string, args []any, scans, returned int, err error) {
	t.Helper()
	limit, ok := selectLimit(query, args)
	require.Truef(t, ok, "listing query has no LIMIT: %s", query)
	require.Positive(t, limit)
	require.LessOrEqual(t, limit, maxListedRows)
	require.LessOrEqualf(t, scans, limit, "reader copied %d rows into memory", scans)
	if err == nil {
		require.LessOrEqual(t, returned, limit)
	}
}

func selectLimit(query string, args []any) (int, bool) {
	normalized := strings.Join(strings.Fields(query), " ")
	loc := limitClause.FindStringSubmatchIndex(normalized)
	if loc == nil {
		return 0, false
	}
	token := normalized[loc[2]:loc[3]]
	if token != "?" {
		n, err := strconv.Atoi(token)
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	}
	argIndex := strings.Count(normalized[:loc[2]], "?")
	if argIndex >= len(args) {
		return 0, false
	}
	return positiveInt(args[argIndex])
}

func positiveInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n > 0
	case int32:
		return int(n), n > 0
	case int64:
		return int(n), n > 0
	case uint32:
		return int(n), n > 0
	case uint64:
		return int(n), n > 0
	default:
		return 0, false
	}
}
