// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	v1opts "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	ctracestore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

const (
	// maxDistinctServiceNames is the most service names the catalog may retain.
	// It is the service-name write cache capacity: that cache only skips repeat
	// inserts, so a bound has to reject a new name instead of evicting an old one.
	maxDistinctServiceNames = 10000

	// maxOperationsPerService is the most operations one service may retain.
	// GetOperations reads a single service partition into one slice, same as
	// GetServices reads service_names. The operation write cache holds 100000
	// keys and evicts; this bound is the query page size, which is smaller.
	maxOperationsPerService = 10000

	// maxCatalogNameLen is the longest service or operation name accepted from a
	// span. Tag indexing already refuses keys and values at this length; catalog
	// names are the caller's string with the same byte length.
	maxCatalogNameLen = 256
)

// These tests are the spec for the Cassandra service and operation catalogs.
// They fail while every distinct name is inserted and a list call scans the
// whole table into one slice.

func TestCassandraServiceNameLengthIsRejectedBeforeInsert(t *testing.T) {
	session, writer := newCatalogWriter(t)
	accepted := strings.Repeat("a", maxCatalogNameLen-1)
	require.NoError(t, writeSpan(t, writer, accepted, "op", 1))
	require.True(t, session.hasService(accepted))

	rejected := strings.Repeat("b", maxCatalogNameLen)
	beforeTraces := session.traceInserts()
	err := writeSpan(t, writer, rejected, "op", 2)
	if err == nil || session.hasService(rejected) || session.traceInserts() != beforeTraces {
		t.Fatalf("service name of %d bytes must be rejected before any insert; err=%v stored=%v traceInserts=%d want %d",
			len(rejected), err, session.hasService(rejected), session.traceInserts(), beforeTraces)
	}
	require.Equal(t, 1, session.serviceCount())
}

func TestCassandraOperationNameLengthIsRejectedBeforeInsert(t *testing.T) {
	session, writer := newCatalogWriter(t)
	const serviceName = "length-ops"
	accepted := strings.Repeat("a", maxCatalogNameLen-1)
	require.NoError(t, writeSpan(t, writer, serviceName, accepted, 1))
	require.Equal(t, 1, session.operationCount(serviceName))

	rejected := strings.Repeat("b", maxCatalogNameLen)
	beforeTraces := session.traceInserts()
	err := writeSpan(t, writer, serviceName, rejected, 2)
	if err == nil || session.hasOperation(serviceName, rejected) || session.traceInserts() != beforeTraces {
		t.Fatalf("operation name of %d bytes must be rejected before any insert; err=%v stored=%v traceInserts=%d want %d",
			len(rejected), err, session.hasOperation(serviceName, rejected), session.traceInserts(), beforeTraces)
	}
	require.Equal(t, 1, session.operationCount(serviceName))
}

func TestCassandraDistinctServiceNamesAreCapped(t *testing.T) {
	session, writer := newCatalogWriter(t)
	for i := 0; i < maxDistinctServiceNames; i++ {
		require.NoError(t, writeSpan(t, writer, fmt.Sprintf("svc-%05d", i), "op", i+1))
	}
	require.Equal(t, maxDistinctServiceNames, session.serviceCount(),
		"the write cache evicts; it must not stop a new name before the cap")

	const overflow = "svc-overflow"
	beforeTraces := session.traceInserts()
	err := writeSpan(t, writer, overflow, "op", maxDistinctServiceNames+1)
	if err == nil || session.hasService(overflow) || session.traceInserts() != beforeTraces {
		t.Fatalf("service name %d must be rejected before any insert; err=%v stored=%v traceInserts=%d want %d",
			maxDistinctServiceNames+1, err, session.hasService(overflow), session.traceInserts(), beforeTraces)
	}
	require.Equal(t, maxDistinctServiceNames, session.serviceCount())
}

func TestCassandraDistinctOperationNamesAreCappedPerService(t *testing.T) {
	session, writer := newCatalogWriter(t)
	const serviceName = "ops-service"
	for i := 0; i < maxOperationsPerService; i++ {
		require.NoError(t, writeSpan(t, writer, serviceName, fmt.Sprintf("op-%05d", i), i+1))
	}
	require.Equal(t, maxOperationsPerService, session.operationCount(serviceName))

	const overflow = "op-overflow"
	beforeTraces := session.traceInserts()
	err := writeSpan(t, writer, serviceName, overflow, maxOperationsPerService+1)
	if err == nil || session.hasOperation(serviceName, overflow) || session.traceInserts() != beforeTraces {
		t.Fatalf("operation name %d for one service must be rejected before any insert; err=%v stored=%v traceInserts=%d want %d",
			maxOperationsPerService+1, err, session.hasOperation(serviceName, overflow), session.traceInserts(), beforeTraces)
	}
	require.Equal(t, maxOperationsPerService, session.operationCount(serviceName))
	require.Equal(t, 1, session.serviceCount())
}

func TestCassandraV1OperationNamesAreCapped(t *testing.T) {
	session := newMemSession()
	session.omitOperationNamesV2 = true
	_, writer := newCatalogWriterFrom(t, session)
	const serviceName = "v1-ops"
	for i := 0; i < maxOperationsPerService; i++ {
		require.NoError(t, writeSpan(t, writer, serviceName, fmt.Sprintf("op-%05d", i), i+1))
	}
	require.Equal(t, maxOperationsPerService, session.operationCount(serviceName))

	const overflow = "op-overflow"
	beforeTraces := session.traceInserts()
	err := writeSpan(t, writer, serviceName, overflow, maxOperationsPerService+1)
	if err == nil || session.hasOperation(serviceName, overflow) || session.traceInserts() != beforeTraces {
		t.Errorf("v1 operation name %d must be rejected before any insert; err=%v stored=%v traceInserts=%d want %d",
			maxOperationsPerService+1, err, session.hasOperation(serviceName, overflow), session.traceInserts(), beforeTraces)
	}

	reader, readerErr := spanstore.NewSpanReader(session, metrics.NullFactory, zap.NewNop(), nooptrace.NewTracerProvider().Tracer("cassandra-catalog"))
	require.NoError(t, readerErr)
	assertCatalogScan(t, session.takeOperationScans, func() int { return session.operationCount(serviceName) }, maxOperationsPerService, func() (int, error) {
		ops, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{ServiceName: serviceName})
		return len(ops), err
	})
}

func TestCassandraGetServicesScansTheWholeUncappedCatalog(t *testing.T) {
	session, writer, reader := newCatalog(t)
	for i := 0; i < maxDistinctServiceNames+1; i++ {
		_ = writeSpan(t, writer, fmt.Sprintf("svc-%05d", i), "op", i+1)
	}
	qs := querysvc.NewQueryService(ctracestore.NewTraceReader(reader), nil, querysvc.QueryServiceOptions{})
	v2 := NewGRPCHandler(qs, GRPCHandlerOptions{Logger: zap.NewNop()})
	v3 := &apiv3.Handler{QueryService: qs}
	mux := http.NewServeMux()
	(&apiv3.HTTPGateway{QueryService: qs, Logger: zap.NewNop()}).RegisterRoutes(mux)
	mcpServices := mcpToolCount(t, qs, "get_services", nil)

	// No credentials are attached. The list handlers do not require any.
	ctx := context.Background()
	checks := []struct {
		name string
		call func() (int, error)
	}{
		{name: "span reader", call: func() (int, error) {
			services, err := reader.GetServices(ctx)
			return len(services), err
		}},
		{name: "v2 trace reader", call: func() (int, error) {
			services, err := ctracestore.NewTraceReader(reader).GetServices(ctx)
			return len(services), err
		}},
		{name: "query service", call: func() (int, error) {
			services, err := qs.GetServices(ctx)
			return len(services), err
		}},
		{name: "grpc v2", call: func() (int, error) {
			resp, err := v2.GetServices(ctx, &api_v2.GetServicesRequest{})
			if err != nil {
				return 0, err
			}
			return len(resp.GetServices()), nil
		}},
		{name: "grpc v3", call: func() (int, error) {
			resp, err := v3.GetServices(ctx, &api_v3.GetServicesRequest{})
			if err != nil {
				return 0, err
			}
			return len(resp.GetServices()), nil
		}},
		{name: "http v3", call: func() (int, error) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody)
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return 0, fmt.Errorf("status %d body %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Services []string `json:"services"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				return 0, err
			}
			return len(body.Services), nil
		}},
		// The tool truncates its reply after QueryService.GetServices has already scanned.
		{name: "mcp get_services", call: mcpServices},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			assertCatalogScan(t, session.takeServiceScans, session.serviceCount, maxDistinctServiceNames, tc.call)
		})
	}
}

func TestCassandraGetOperationsScansTheWholeUncappedPartition(t *testing.T) {
	session, writer, reader := newCatalog(t)
	const serviceName = "ops-service"
	for i := 0; i < maxOperationsPerService+1; i++ {
		_ = writeSpan(t, writer, serviceName, fmt.Sprintf("op-%05d", i), i+1)
	}
	qs := querysvc.NewQueryService(ctracestore.NewTraceReader(reader), nil, querysvc.QueryServiceOptions{})
	v2 := NewGRPCHandler(qs, GRPCHandlerOptions{Logger: zap.NewNop()})
	v3 := &apiv3.Handler{QueryService: qs}
	mux := http.NewServeMux()
	(&apiv3.HTTPGateway{QueryService: qs, Logger: zap.NewNop()}).RegisterRoutes(mux)
	mcpOps := mcpToolCount(t, qs, "get_span_names", map[string]any{"service_name": serviceName})
	mcpOpsByKind := mcpToolCount(t, qs, "get_span_names", map[string]any{"service_name": serviceName, "span_kind": "SERVER"})
	query := tracestore.OperationQueryParams{ServiceName: serviceName}
	ctx := context.Background()

	checks := []struct {
		name string
		call func() (int, error)
	}{
		{name: "span reader", call: func() (int, error) {
			ops, err := reader.GetOperations(ctx, query)
			return len(ops), err
		}},
		{name: "v2 trace reader", call: func() (int, error) {
			ops, err := ctracestore.NewTraceReader(reader).GetOperations(ctx, query)
			return len(ops), err
		}},
		{name: "query service", call: func() (int, error) {
			ops, err := qs.GetOperations(ctx, query)
			return len(ops), err
		}},
		{name: "grpc v2", call: func() (int, error) {
			resp, err := v2.GetOperations(ctx, &api_v2.GetOperationsRequest{Service: serviceName})
			if err != nil {
				return 0, err
			}
			return len(resp.GetOperations()), nil
		}},
		{name: "grpc v3", call: func() (int, error) {
			resp, err := v3.GetOperations(ctx, &api_v3.GetOperationsRequest{Service: serviceName})
			if err != nil {
				return 0, err
			}
			return len(resp.GetOperations()), nil
		}},
		{name: "http v3", call: func() (int, error) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v3/operations?service="+serviceName, http.NoBody)
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return 0, fmt.Errorf("status %d body %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Operations []json.RawMessage `json:"operations"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				return 0, err
			}
			return len(body.Operations), nil
		}},
		// span_kind is a second statement in the same reader. It still appends every scanned row.
		{name: "span reader span kind", call: func() (int, error) {
			ops, err := reader.GetOperations(ctx, tracestore.OperationQueryParams{ServiceName: serviceName, SpanKind: "server"})
			return len(ops), err
		}},
		{name: "grpc v2 span kind", call: func() (int, error) {
			resp, err := v2.GetOperations(ctx, &api_v2.GetOperationsRequest{Service: serviceName, SpanKind: "server"})
			if err != nil {
				return 0, err
			}
			return len(resp.GetOperations()), nil
		}},
		{name: "http v3 span kind", call: func() (int, error) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v3/operations?service="+serviceName+"&spanKind=server", http.NoBody)
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return 0, fmt.Errorf("status %d body %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Operations []json.RawMessage `json:"operations"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				return 0, err
			}
			return len(body.Operations), nil
		}},
		{name: "mcp get_span_names", call: mcpOps},
		{name: "mcp get_span_names span kind", call: mcpOpsByKind},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			assertCatalogScan(t, session.takeOperationScans, func() int { return session.operationCount(serviceName) }, maxOperationsPerService, tc.call)
		})
	}
}

// mcpToolCount calls one MCP tool through the streamable HTTP handler and
// returns the pre-truncation total_count from the tool output.
func mcpToolCount(t *testing.T, qs *querysvc.QueryService, tool string, args any) func() (int, error) {
	t.Helper()
	handler := mcptools.NewHandler(
		telemetry.NoopSettings(),
		qs,
		tenancy.NewManager(&tenancy.Options{}),
		mcptools.DefaultServerParams(),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-limit", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   server.URL,
		HTTPClient: server.Client(),
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return func() (int, error) {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			return 0, err
		}
		if result.IsError {
			return 0, fmt.Errorf("mcp %s: %v", tool, result.Content)
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return 0, err
		}
		var body struct {
			TotalCount int `json:"total_count"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return 0, err
		}
		return body.TotalCount, nil
	}
}

// assertCatalogScan calls the list operation twice. Each call must scan every
// stored name and no name that was not stored. The stored count itself has to
// stay within the cap, because the scan holds those names in one slice.
func assertCatalogScan(t *testing.T, take func() []int, stored func() int, limit int, call func() (int, error)) {
	t.Helper()
	take()
	first, err := call()
	require.NoError(t, err)
	firstScans := take()
	second, err := call()
	require.NoError(t, err)
	secondScans := take()

	count := stored()
	if len(firstScans) != 1 || firstScans[0] != count || first != count ||
		len(secondScans) != 1 || secondScans[0] != count || second != count ||
		count > limit {
		t.Fatalf("list call scanned the catalog into one response: stored=%d cap=%d first=%d scans=%v second=%d scans=%v",
			count, limit, first, firstScans, second, secondScans)
	}
}

func newCatalog(t *testing.T) (*memSession, *ctracestore.TraceWriter, *spanstore.SpanReader) {
	t.Helper()
	session, writer := newCatalogWriter(t)
	reader, err := spanstore.NewSpanReader(
		session,
		metrics.NullFactory,
		zap.NewNop(),
		nooptrace.NewTracerProvider().Tracer("cassandra-catalog"),
	)
	require.NoError(t, err)
	return session, writer, reader
}

func newCatalogWriter(t *testing.T) (*memSession, *ctracestore.TraceWriter) {
	t.Helper()
	return newCatalogWriterFrom(t, newMemSession())
}

func newCatalogWriterFrom(t *testing.T, session *memSession) (*memSession, *ctracestore.TraceWriter) {
	t.Helper()
	// Production default. A non-zero TTL turns on the write cache.
	writer, err := ctracestore.NewTraceWriter(
		session,
		v1opts.NewOptions().SpanStoreWriteCacheTTL,
		metrics.NullFactory,
		zap.NewNop(),
	)
	require.NoError(t, err)
	return session, writer
}

func writeSpan(t *testing.T, writer *ctracestore.TraceWriter, serviceName, operation string, n int) error {
	t.Helper()
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, serviceName)
	sp := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	sp.SetName(operation)
	sp.SetKind(ptrace.SpanKindServer)
	var tid pcommon.TraceID
	binary.BigEndian.PutUint64(tid[8:], uint64(n))
	var sid pcommon.SpanID
	binary.BigEndian.PutUint64(sid[:], uint64(n))
	sp.SetTraceID(tid)
	sp.SetSpanID(sid)
	sp.SetStartTimestamp(pcommon.Timestamp(1_000_000_000))
	sp.SetEndTimestamp(pcommon.Timestamp(2_000_000_000))
	// Same sanitizer the storage exporter runs before WriteTraces.
	td = sanitizer.Sanitize(td)
	return writer.WriteTraces(context.Background(), td)
}

// memSession is the Cassandra session the catalog code drives. INSERT primary
// keys collapse to one row. A SELECT with no LIMIT yields every row; gocql
// paging does not stop Iter.Scan, so PageSize is not a result cap. A LIMIT in
// the statement is.
type memSession struct {
	mu             sync.Mutex
	services       map[string]struct{}
	operations     map[string]map[string][2]string
	tracesInserted int
	// omitOperationNamesV2 reports the v2 table missing so the writer and reader
	// fall back to operation_names, which has the same uncapped scan.
	omitOperationNamesV2 bool
	serviceScans         []int
	operationScan        []int
}

func newMemSession() *memSession {
	return &memSession{
		services:   map[string]struct{}{},
		operations: map[string]map[string][2]string{},
	}
}

func (s *memSession) Query(stmt string, values ...any) cassandra.Query {
	return &memQuery{session: s, stmt: stmt, values: append([]any(nil), values...)}
}

func (s *memSession) Close() {}

func (s *memSession) serviceCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.services)
}

func (s *memSession) hasService(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.services[name]
	return ok
}

func (s *memSession) operationCount(serviceName string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.operations[serviceName])
}

func (s *memSession) hasOperation(serviceName, operation string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.operations[serviceName] {
		if row[1] == operation {
			return true
		}
	}
	return false
}

func (s *memSession) traceInserts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tracesInserted
}

func (s *memSession) takeServiceScans() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]int(nil), s.serviceScans...)
	s.serviceScans = nil
	return out
}

func (s *memSession) takeOperationScans() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]int(nil), s.operationScan...)
	s.operationScan = nil
	return out
}

func (s *memSession) exec(stmt string, values []any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	low := strings.ToLower(stmt)
	if s.omitOperationNamesV2 && strings.Contains(low, "operation_names_v2") {
		return errors.New("unconfigured table operation_names_v2")
	}
	switch {
	case strings.Contains(low, "into service_names("):
		s.services[values[0].(string)] = struct{}{}
	case strings.Contains(low, "into operation_names_v2("):
		s.putOperationLocked(values[0].(string), values[1].(string), values[2].(string))
	case strings.Contains(low, "into operation_names("):
		s.putOperationLocked(values[0].(string), "", values[1].(string))
	case strings.Contains(low, "into traces("):
		s.tracesInserted++
	default:
		// Index inserts and the operation_names existence probe.
	}
	return nil
}

func (s *memSession) putOperationLocked(serviceName, kind, operation string) {
	rows := s.operations[serviceName]
	if rows == nil {
		rows = map[string][2]string{}
		s.operations[serviceName] = rows
	}
	rows[kind+"\x00"+operation] = [2]string{kind, operation}
}

type scanKind int

const (
	scanOther scanKind = iota
	scanServices
	scanOperations
)

func (s *memSession) rows(stmt string, values []any) (scanKind, [][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	low := strings.ToLower(stmt)
	var kind scanKind
	var rows [][]string
	switch {
	case strings.Contains(low, "from service_names"):
		kind = scanServices
		rows = make([][]string, 0, len(s.services))
		for name := range s.services {
			rows = append(rows, []string{name})
		}
	case strings.Contains(low, "from operation_names_v2") && strings.Contains(low, "span_kind"):
		kind = scanOperations
		if len(values) == 0 {
			break
		}
		serviceName := values[0].(string)
		var kindFilter string
		filterKind := strings.Contains(low, "span_kind = ?") || strings.Contains(low, "span_kind=?")
		if filterKind && len(values) > 1 {
			kindFilter = values[1].(string)
		}
		for _, row := range s.operations[serviceName] {
			if filterKind && row[0] != kindFilter {
				continue
			}
			rows = append(rows, []string{row[0], row[1]})
		}
	case strings.Contains(low, "from operation_names") && !strings.Contains(low, "operation_names_v2"):
		kind = scanOperations
		if len(values) == 0 {
			break
		}
		serviceName := values[0].(string)
		for _, row := range s.operations[serviceName] {
			rows = append(rows, []string{row[1]})
		}
	default:
		return scanOther, nil
	}
	if n, ok := statementLimit(low); ok && n < len(rows) {
		rows = rows[:n]
	}
	return kind, rows
}

func (s *memSession) recordScans(kind scanKind, n int) {
	if kind == scanOther {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case scanServices:
		s.serviceScans = append(s.serviceScans, n)
	case scanOperations:
		s.operationScan = append(s.operationScan, n)
	default:
	}
}

var limitPattern = regexp.MustCompile(`\blimit\s+(\d+)`)

func statementLimit(lowerStmt string) (int, bool) {
	m := limitPattern.FindStringSubmatch(lowerStmt)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

type memQuery struct {
	session *memSession
	stmt    string
	values  []any
}

func (q *memQuery) Exec() error {
	return q.session.exec(q.stmt, q.values)
}

func (q *memQuery) String() string { return q.stmt }

func (q *memQuery) ScanCAS(...any) (bool, error) {
	return false, fmt.Errorf("lightweight transaction is not used by the catalog")
}

func (q *memQuery) Iter() cassandra.Iterator {
	kind, rows := q.session.rows(q.stmt, q.values)
	return &memIter{session: q.session, kind: kind, rows: rows}
}

func (q *memQuery) Bind(v ...any) cassandra.Query {
	return &memQuery{session: q.session, stmt: q.stmt, values: append([]any(nil), v...)}
}

func (q *memQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

// PageSize is accepted and ignored. The driver still walks every page.
func (q *memQuery) PageSize(int) cassandra.Query { return q }

type memIter struct {
	session *memSession
	kind    scanKind
	rows    [][]string
	pos     int
	scans   int
	closed  bool
}

func (it *memIter) Scan(dest ...any) bool {
	if it.pos >= len(it.rows) {
		return false
	}
	row := it.rows[it.pos]
	it.pos++
	it.scans++
	for i := range dest {
		ptr, ok := dest[i].(*string)
		if !ok || i >= len(row) {
			continue
		}
		*ptr = row[i]
	}
	return true
}

func (it *memIter) Close() error {
	if !it.closed {
		it.closed = true
		it.session.recordScans(it.kind, it.scans)
	}
	return nil
}
