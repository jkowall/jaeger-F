// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	app "github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/tracestoremetrics"
	cstracestore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// Bounds the Cassandra operation catalog must enforce. The writer stores every
// distinct (service, span kind, operation name) and GetOperations scans the
// whole service partition into one slice. These limits are the fix: a longer
// name is refused before the catalog insert, a service cannot grow past the
// distinct-name cap (including names already stored), and every list query
// carries a CQL LIMIT no larger than the page size. gocql ships the statement
// unchanged and Iter.Scan follows every page, so a client page size is not a
// substitute for LIMIT.
const (
	maxOperationNameBytes   = 256
	maxOperationsPerService = 128
	maxOperationsReturned   = 128
)

func TestOperationCatalogRejectsOversizedNameBeforeInsert(t *testing.T) {
	session := newCatalogSession(true, false)
	writer := newCatalogWriter(t, session)
	service := "checkout"
	accepted := strings.Repeat("a", maxOperationNameBytes)
	rejected := strings.Repeat("b", maxOperationNameBytes+1)

	require.NoError(t, writeOperation(t, writer, service, accepted, ptrace.SpanKindServer))
	require.Equal(t, []string{accepted}, session.insertedOperationNames())
	require.Equal(t, 1, session.operationCount(service))

	err := writeOperation(t, writer, service, rejected, ptrace.SpanKindServer)
	require.Error(t, err)
	require.NotContains(t, session.insertedOperationNames(), rejected)
	require.Equal(t, 1, session.operationCount(service))
}

func TestOperationCatalogCapsDistinctNamesPerService(t *testing.T) {
	session := newCatalogSession(true, false)
	writer := newCatalogWriter(t, session)
	service := "checkout"

	for i := 0; i < maxOperationsPerService; i++ {
		name := operationName(i)
		require.NoError(t, writeOperation(t, writer, service, name, ptrace.SpanKindServer))
	}
	require.Equal(t, maxOperationsPerService, session.operationCount(service))

	extra := operationName(maxOperationsPerService)
	err := writeOperation(t, writer, service, extra, ptrace.SpanKindServer)
	require.Error(t, err)
	require.NotContains(t, session.insertedOperationNames(), extra)
	require.Equal(t, maxOperationsPerService, session.operationCount(service))

	// A second service still accepts a name. The cap is per service.
	require.NoError(t, writeOperation(t, writer, "payments", "charge", ptrace.SpanKindServer))
	require.Equal(t, 1, session.operationCount("payments"))
}

func TestOperationCatalogCapCountsRowsAlreadyStored(t *testing.T) {
	session := newCatalogSession(true, false)
	service := "checkout"
	for i := 0; i < maxOperationsPerService; i++ {
		session.seedV2(service, string(model.SpanKindServer), operationName(i))
	}
	writer := newCatalogWriter(t, session)

	extra := "one-more-operation"
	err := writeOperation(t, writer, service, extra, ptrace.SpanKindServer)
	require.Error(t, err)
	require.NotContains(t, session.insertedOperationNames(), extra)
	require.Equal(t, maxOperationsPerService, session.operationCount(service))

	// Re-writing a name that is already stored stays an upsert.
	err = writeOperation(t, writer, service, operationName(0), ptrace.SpanKindServer)
	require.NoError(t, err)
	require.Equal(t, maxOperationsPerService, session.operationCount(service))
}

func TestOperationCatalogV1CapsDistinctNamesPerService(t *testing.T) {
	session := newCatalogSession(false, true)
	writer := newCatalogWriter(t, session)
	service := "checkout"

	for i := 0; i < maxOperationsPerService; i++ {
		require.NoError(t, writeOperation(t, writer, service, operationName(i), ptrace.SpanKindServer))
	}
	extra := operationName(maxOperationsPerService)
	err := writeOperation(t, writer, service, extra, ptrace.SpanKindInternal)
	require.Error(t, err)
	require.NotContains(t, session.insertedOperationNames(), extra)
	require.Equal(t, maxOperationsPerService, session.operationCount(service))

	rejected := strings.Repeat("c", maxOperationNameBytes+1)
	err = writeOperation(t, writer, "other", rejected, ptrace.SpanKindServer)
	require.Error(t, err)
	require.NotContains(t, session.insertedOperationNames(), rejected)
}

func TestGetOperationsV2LimitsMaterializedRows(t *testing.T) {
	session := newCatalogSession(true, false)
	service := "checkout"
	serverRows := maxOperationsReturned + 32
	const clientRows = 3
	for i := 0; i < serverRows; i++ {
		session.seedV2(service, string(model.SpanKindServer), operationName(i))
	}
	// A handful of another kind must not hide an unbounded scan of the server kind.
	for i := 0; i < clientRows; i++ {
		session.seedV2(service, string(model.SpanKindClient), "client-"+operationName(i))
	}
	reader := newCatalogReader(t, session)

	session.clearReads()
	ops, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
	})
	require.NoError(t, err)
	assertListBounded(t, session.readsSnapshot(), false, len(ops), serverRows+clientRows)
	require.NotEmpty(t, ops)

	session.clearReads()
	byKind, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
		SpanKind:    string(model.SpanKindServer),
	})
	require.NoError(t, err)
	assertListBounded(t, session.readsSnapshot(), false, len(byKind), serverRows)
	for _, op := range byKind {
		require.Equal(t, string(model.SpanKindServer), op.SpanKind)
	}

	session.clearReads()
	clients, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
		SpanKind:    string(model.SpanKindClient),
	})
	require.NoError(t, err)
	require.Len(t, clients, 3)
	assertListBounded(t, session.readsSnapshot(), false, len(clients), 3)
}

func TestGetOperationsV2ReturnsSmallCatalog(t *testing.T) {
	session := newCatalogSession(true, false)
	service := "checkout"
	for i := 0; i < 3; i++ {
		session.seedV2(service, string(model.SpanKindServer), operationName(i))
	}
	reader := newCatalogReader(t, session)
	session.clearReads()
	ops, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
	})
	require.NoError(t, err)
	require.Len(t, ops, 3)
	assertListBounded(t, session.readsSnapshot(), false, len(ops), 3)
}

func TestGetOperationsV1LimitsMaterializedRows(t *testing.T) {
	session := newCatalogSession(false, true)
	service := "checkout"
	seeded := maxOperationsReturned + 32
	for i := 0; i < seeded; i++ {
		session.seedV1(service, operationName(i))
	}
	reader := newCatalogReader(t, session)
	session.clearReads()
	ops, err := reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
	})
	require.NoError(t, err)
	assertListBounded(t, session.readsSnapshot(), true, len(ops), seeded)
	require.NotEmpty(t, ops)

	session.clearReads()
	// A kind filter on the v1 table still has to bound the scan. v1 rows have
	// no span kind, and the query ignores the kind, so the whole partition is
	// what would be loaded.
	ops, err = reader.GetOperations(context.Background(), tracestore.OperationQueryParams{
		ServiceName: service,
		SpanKind:    string(model.SpanKindServer),
	})
	require.NoError(t, err)
	assertListBounded(t, session.readsSnapshot(), true, len(ops), seeded)
}

func TestQueryAPIsReturnBoundedOperationList(t *testing.T) {
	session := newCatalogSession(true, false)
	service := "checkout"
	seeded := maxOperationsReturned + 32
	for i := 0; i < seeded; i++ {
		session.seedV2(service, string(model.SpanKindServer), operationName(i))
	}
	reader := newCatalogReader(t, session)
	qs := querysvc.NewQueryService(reader, nil, querysvc.QueryServiceOptions{})

	session.clearReads()
	v2resp, err := app.NewGRPCHandler(qs, app.GRPCHandlerOptions{}).GetOperations(
		context.Background(),
		&api_v2.GetOperationsRequest{Service: service},
	)
	require.NoError(t, err)
	require.NotNil(t, v2resp)
	assertListBounded(t, session.readsSnapshot(), false, len(v2resp.Operations), seeded)
	require.LessOrEqual(t, len(v2resp.OperationNames), maxOperationsReturned)
	require.NotEmpty(t, v2resp.Operations)

	session.clearReads()
	v3resp, err := (&apiv3.Handler{QueryService: qs}).GetOperations(
		context.Background(),
		&api_v3.GetOperationsRequest{Service: service},
	)
	require.NoError(t, err)
	require.NotNil(t, v3resp)
	assertListBounded(t, session.readsSnapshot(), false, len(v3resp.Operations), seeded)

	session.clearReads()
	gateway := apiv3.HTTPGateway{QueryService: qs, Logger: zap.NewNop()}
	mux := http.NewServeMux()
	gateway.RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, "/api/v3/operations?service="+service, http.NoBody)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var body api_v3.GetOperationsResponse
	require.NoError(t, jsonpb.Unmarshal(rec.Body, &body))
	assertListBounded(t, session.readsSnapshot(), false, len(body.Operations), seeded)
}

func assertListBounded(t *testing.T, reads []*readCapture, v1 bool, got, seeded int) {
	t.Helper()
	// The slice handed to the query API is the allocation that exhausts the
	// process. Check it before the statement shape so a full-partition read
	// fails even if a later assertion is what a partial fix addresses.
	if seeded > maxOperationsReturned {
		require.Lessf(t, got, seeded,
			"GetOperations materialized %d of %d catalog rows; queries=%v",
			got, seeded, readStmts(reads))
	}
	require.LessOrEqualf(t, got, maxOperationsReturned,
		"GetOperations returned %d rows; queries=%v", got, readStmts(reads))

	lists := operationListReads(reads, v1)
	require.NotEmptyf(t, lists, "GetOperations did not query the operation catalog; queries=%v", readStmts(reads))
	for _, q := range lists {
		require.GreaterOrEqualf(t, q.limit, 0,
			"catalog query has no LIMIT, so the driver pages through the whole partition: %s", q.stmt)
		require.LessOrEqualf(t, q.limit, maxOperationsReturned,
			"LIMIT %d is above the catalog page size in %s", q.limit, q.stmt)
		require.LessOrEqualf(t, q.yielded, maxOperationsReturned,
			"scan materialized %d rows from %s", q.yielded, q.stmt)
		// PageSize alone must not be treated as a cap. The stand-in ignores it,
		// matching gocql, which fetches the next page while Cassandra sets the
		// more-pages flag.
		require.LessOrEqualf(t, q.yielded, q.limit, "scan returned more rows than LIMIT in %s", q.stmt)
	}
}

func operationListReads(reads []*readCapture, v1 bool) []*readCapture {
	var out []*readCapture
	for _, r := range reads {
		stmt := strings.ToLower(r.stmt)
		if !strings.HasPrefix(strings.TrimSpace(stmt), "select") || strings.Contains(stmt, "count(") {
			continue
		}
		if v1 {
			if strings.Contains(stmt, "operation_names_v2") || !strings.Contains(stmt, "operation_names") {
				continue
			}
			out = append(out, r)
			continue
		}
		if strings.Contains(stmt, "operation_names_v2") && strings.Contains(stmt, "operation_name") {
			out = append(out, r)
		}
	}
	return out
}

func readStmts(reads []*readCapture) []string {
	out := make([]string, len(reads))
	for i, r := range reads {
		out[i] = r.stmt
	}
	return out
}

var traceSeq atomic.Uint64

func operationName(i int) string {
	return "op-" + strconv.Itoa(i)
}

func writeOperation(t *testing.T, w *cstracestore.TraceWriter, service, name string, kind ptrace.SpanKind) error {
	t.Helper()
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(name)
	span.SetKind(kind)
	var traceID pcommon.TraceID
	binaryPutUint64(traceID[8:], traceSeq.Add(1))
	span.SetTraceID(traceID)
	var spanID pcommon.SpanID
	spanID[7] = 1
	span.SetSpanID(spanID)
	span.SetStartTimestamp(1_000)
	span.SetEndTimestamp(2_000)
	return w.WriteTraces(context.Background(), sanitizer.Sanitize(td))
}

func binaryPutUint64(b []byte, v uint64) {
	b[0] = byte(v >> 56)
	b[1] = byte(v >> 48)
	b[2] = byte(v >> 40)
	b[3] = byte(v >> 32)
	b[4] = byte(v >> 24)
	b[5] = byte(v >> 16)
	b[6] = byte(v >> 8)
	b[7] = byte(v)
}

func newCatalogWriter(t *testing.T, session *catalogSession) *cstracestore.TraceWriter {
	t.Helper()
	writer, err := cstracestore.NewTraceWriter(session, 12*time.Hour, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, writer.Close())
	})
	return writer
}

func newCatalogReader(t *testing.T, session *catalogSession) tracestore.Reader {
	t.Helper()
	core, err := spanstore.NewSpanReader(
		session,
		metrics.NullFactory,
		zap.NewNop(),
		noop.NewTracerProvider().Tracer("operation-catalog-test"),
	)
	require.NoError(t, err)
	return tracestoremetrics.NewReaderDecorator(cstracestore.NewTraceReader(core), metrics.NullFactory)
}

// catalogSession is an in-process stand-in for the operation catalog tables.
// Inserts upsert the primary key. Selects apply CQL LIMIT (integer or bind
// marker) and equality filters, then yield every remaining row. They do not
// apply Query.PageSize: gocql's page size only slices each fetch, and Scan
// continues while the server reports more pages.
type catalogSession struct {
	mu       sync.Mutex
	hasV2    bool
	hasV1    bool
	v2       []catalogRow
	v1       []catalogRow
	inserted []string
	reads    []*readCapture
}

type catalogRow struct {
	service string
	kind    string
	name    string
}

type readCapture struct {
	stmt    string
	limit   int
	yielded int
}

func newCatalogSession(v2, v1 bool) *catalogSession {
	return &catalogSession{hasV2: v2, hasV1: v1}
}

func (s *catalogSession) seedV2(service, kind, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	upsertRow(&s.v2, catalogRow{service: service, kind: kind, name: name})
}

func (s *catalogSession) seedV1(service, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	upsertRow(&s.v1, catalogRow{service: service, name: name})
}

func (s *catalogSession) operationCount(service string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	rows := s.v2
	if !s.hasV2 {
		rows = s.v1
	}
	for _, row := range rows {
		if row.service == service {
			n++
		}
	}
	return n
}

func (s *catalogSession) insertedOperationNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.inserted...)
}

func (s *catalogSession) clearReads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = nil
}

func (s *catalogSession) readsSnapshot() []*readCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*readCapture{}, s.reads...)
}

func (s *catalogSession) Query(stmt string, values ...any) cassandra.Query {
	return &catalogQuery{session: s, stmt: stmt, args: append([]any{}, values...)}
}

func (*catalogSession) Close() {}

func upsertRow(rows *[]catalogRow, row catalogRow) {
	for _, existing := range *rows {
		if existing.service == row.service && existing.kind == row.kind && existing.name == row.name {
			return
		}
	}
	*rows = append(*rows, row)
}

type catalogQuery struct {
	session *catalogSession
	stmt    string
	args    []any
}

func (q *catalogQuery) Exec() error {
	s := q.session
	s.mu.Lock()
	defer s.mu.Unlock()
	stmt := q.stmt
	if strings.Contains(stmt, "SELECT *") {
		if strings.Contains(stmt, "operation_names_v2") {
			if !s.hasV2 {
				return errMissingTable
			}
			return nil
		}
		if strings.Contains(stmt, "operation_names") {
			if !s.hasV1 {
				return errMissingTable
			}
			return nil
		}
		return nil
	}
	if !strings.Contains(strings.ToUpper(stmt), "INSERT") {
		return nil
	}
	if strings.Contains(stmt, "operation_names_v2") {
		if len(q.args) < 3 {
			return nil
		}
		service, ok1 := q.args[0].(string)
		kind, ok2 := q.args[1].(string)
		name, ok3 := q.args[2].(string)
		if ok1 && ok2 && ok3 {
			upsertRow(&s.v2, catalogRow{service: service, kind: kind, name: name})
			s.inserted = append(s.inserted, name)
		}
		return nil
	}
	if strings.Contains(stmt, "operation_names") {
		if len(q.args) < 2 {
			return nil
		}
		service, ok1 := q.args[0].(string)
		name, ok2 := q.args[1].(string)
		if ok1 && ok2 {
			upsertRow(&s.v1, catalogRow{service: service, name: name})
			s.inserted = append(s.inserted, name)
		}
	}
	return nil
}

func (q *catalogQuery) String() string { return q.stmt }

func (*catalogQuery) ScanCAS(...any) (bool, error) { return false, nil }

func (q *catalogQuery) Iter() cassandra.Iterator {
	s := q.session
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, limit := s.materializeLocked(q.stmt, q.args)
	capture := &readCapture{stmt: q.stmt, limit: limit}
	s.reads = append(s.reads, capture)
	return &catalogIter{rows: rows, capture: capture}
}

func (q *catalogQuery) Bind(v ...any) cassandra.Query {
	return &catalogQuery{session: q.session, stmt: q.stmt, args: append([]any{}, v...)}
}

func (q *catalogQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *catalogQuery) PageSize(int) cassandra.Query { return q }

var errMissingTable = errors.New("table does not exist")

func (s *catalogSession) materializeLocked(stmt string, args []any) ([][]any, int) {
	limit := cqlLimit(stmt, args)
	v2 := strings.Contains(stmt, "operation_names_v2")
	source := s.v1
	if v2 {
		source = s.v2
	}
	filter := equalityFilters(stmt, args)
	matched := make([]catalogRow, 0, len(source))
	for _, row := range source {
		if filter.hasService && row.service != filter.service {
			continue
		}
		if filter.hasKind && row.kind != filter.kind {
			continue
		}
		if filter.hasName && row.name != filter.name {
			continue
		}
		matched = append(matched, row)
	}
	if strings.Contains(strings.ToLower(stmt), "count(") {
		return [][]any{{int64(len(matched))}}, limit
	}
	if limit >= 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	cols := selectedColumns(stmt)
	out := make([][]any, len(matched))
	for i, row := range matched {
		projected := make([]any, len(cols))
		for c, col := range cols {
			switch col {
			case "service_name":
				projected[c] = row.service
			case "span_kind":
				projected[c] = row.kind
			case "operation_name":
				projected[c] = row.name
			default:
				projected[c] = ""
			}
		}
		out[i] = projected
	}
	return out, limit
}

type catalogIter struct {
	rows    [][]any
	i       int
	capture *readCapture
}

func (it *catalogIter) Scan(dest ...any) bool {
	if it.i >= len(it.rows) {
		return false
	}
	row := it.rows[it.i]
	it.i++
	it.capture.yielded++
	for i, d := range dest {
		if i >= len(row) {
			break
		}
		switch p := d.(type) {
		case *string:
			if v, ok := row[i].(string); ok {
				*p = v
			}
		case *int:
			*p = int(asInt64(row[i]))
		case *int32:
			*p = int32(asInt64(row[i]))
		case *int64:
			*p = asInt64(row[i])
		default:
		}
	}
	return true
}

func (*catalogIter) Close() error { return nil }

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	default:
		return 0
	}
}

var (
	limitRE = regexp.MustCompile(`(?i)\blimit\s+(\d+|\?)`)
	eqRE    = regexp.MustCompile(`(?i)(service_name|span_kind|operation_name)\s*=\s*\?`)
)

// cqlLimit is Cassandra's SELECT LIMIT: the last LIMIT in the statement, as an
// integer or a bind marker. -1 means the statement does not limit the rows.
func cqlLimit(stmt string, args []any) int {
	locs := limitRE.FindAllStringSubmatchIndex(stmt, -1)
	if len(locs) == 0 {
		return -1
	}
	loc := locs[len(locs)-1]
	token := stmt[loc[2]:loc[3]]
	if token != "?" {
		n, err := strconv.Atoi(token)
		if err != nil {
			return -1
		}
		return n
	}
	ph := strings.Count(stmt[:loc[3]], "?") - 1
	if ph < 0 || ph >= len(args) {
		return -1
	}
	switch v := args[ph].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	default:
		return -1
	}
}

type columnFilter struct {
	service    string
	kind       string
	name       string
	hasService bool
	hasKind    bool
	hasName    bool
}

func equalityFilters(stmt string, args []any) columnFilter {
	var filter columnFilter
	matches := eqRE.FindAllStringSubmatch(stmt, -1)
	locs := eqRE.FindAllStringSubmatchIndex(stmt, -1)
	for i, loc := range locs {
		ph := strings.Count(stmt[:loc[1]], "?") - 1
		if ph < 0 || ph >= len(args) {
			continue
		}
		val, ok := args[ph].(string)
		if !ok {
			continue
		}
		switch strings.ToLower(matches[i][1]) {
		case "service_name":
			filter.service, filter.hasService = val, true
		case "span_kind":
			filter.kind, filter.hasKind = val, true
		case "operation_name":
			filter.name, filter.hasName = val, true
		default:
		}
	}
	return filter
}

func selectedColumns(stmt string) []string {
	lower := strings.ToLower(stmt)
	sel := strings.Index(lower, "select")
	from := strings.Index(lower, "from")
	if sel < 0 || from < 0 || from < sel {
		return nil
	}
	part := stmt[sel+len("select") : from]
	var cols []string
	for _, c := range strings.Split(part, ",") {
		c = strings.TrimSpace(c)
		if c == "" || c == "*" {
			continue
		}
		if i := strings.LastIndex(c, " "); i >= 0 {
			c = c[i+1:]
		}
		c = strings.Trim(c, `"`)
		cols = append(cols, strings.ToLower(c))
	}
	return cols
}
