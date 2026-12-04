// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/tracestoremetrics"
	casstore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// spanCap is the query-service MaxTraceSize these tests configure. storedSpans is
// larger, and each stored span is its own traces-table row (distinct span id).
// A read may look at one row past the cap to see that the trace continues.
const (
	spanCap      = 4
	storedSpans  = 12
	maxSpanScans = spanCap + 1

	attackTraceHex = "00000000000000010000000000000002"
	serviceName    = "frontend"
)

// TestGetTraceDoesNotLoadEverySpanOfAnOverCapTrace is the query API GetTrace path:
// many exports of one trace id, then GET /api/v3/traces/{id}. The query service is
// configured with MaxTraceSize. The Cassandra read must stop at that cap.
func TestGetTraceDoesNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()

	rr := h.get("/api/v3/traces/" + attackTraceHex)
	h.requireSpanScansBounded(t)
	if rr.Code == http.StatusOK {
		require.LessOrEqual(t, responseSpanCount(t, rr), spanCap)
	}
}

// TestGetTraceRawDoesNotLoadEverySpanOfAnOverCapTrace is the same request with
// rawTraces=true. That flag skips the query-service aggregator, so the reader
// itself has to enforce the cap.
func TestGetTraceRawDoesNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()

	rr := h.get("/api/v3/traces/" + attackTraceHex + "?rawTraces=true")
	h.requireSpanScansBounded(t)
	if rr.Code == http.StatusOK {
		require.LessOrEqual(t, responseSpanCount(t, rr), spanCap)
	}
}

// TestFindTracesDoesNotLoadEverySpanOfAnOverCapTrace searches by service. The
// index query is limited; the following per-trace load is the uncapped read.
func TestFindTracesDoesNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()

	rr := h.get("/api/v3/traces?" + h.searchQuery().Encode())
	h.requireSpanScansBounded(t)
	if rr.Code == http.StatusOK {
		require.LessOrEqual(t, responseSpanCount(t, rr), spanCap)
	}
}

// TestFindTraceSummariesDoesNotLoadEverySpanOfAnOverCapTrace hits the Cassandra
// summary fallback, which loads each trace through the same span read.
func TestFindTraceSummariesDoesNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()

	rr := h.get("/api/v3/trace-summaries?" + h.searchQuery().Encode())
	h.requireSpanScansBounded(t)
	if rr.Code == http.StatusOK {
		require.LessOrEqual(t, strings.Count(rr.Body.String(), `"spanCount":`), 1)
	}
}

// TestPaginatedTraceSummariesDoNotLoadEverySpanOfAnOverCapTrace sends a page size.
// Cassandra does not page trace search, so the page size becomes a trace-count
// bound. It is not a span cap, and the trace load still has to stop at MaxTraceSize.
func TestPaginatedTraceSummariesDoNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()

	q := h.searchQuery()
	q.Del("query.searchDepth")
	q.Set("query.pagination.pageSize", "10")
	rr := h.get("/api/v3/trace-summaries?" + q.Encode())
	h.requireSpanScansBounded(t)
	if rr.Code == http.StatusOK {
		require.LessOrEqual(t, strings.Count(rr.Body.String(), `"spanCount":`), 1)
	}
}

// TestArchiveTraceDoesNotLoadEverySpanOfAnOverCapTrace archives through the
// query service, which loads the trace with GetTraces before writing it.
func TestArchiveTraceDoesNotLoadEverySpanOfAnOverCapTrace(t *testing.T) {
	h := newSpanLoadHarness(t, storedSpans)
	h.resetScans()
	archive := &captureArchive{}
	h.qs = querysvc.NewQueryService(h.reader, nil, querysvc.QueryServiceOptions{
		MaxTraceSize:       spanCap,
		ArchiveTraceWriter: archive,
	})

	err := h.qs.ArchiveTrace(t.Context(), tracestore.GetTraceParams{TraceID: h.traceID})
	h.requireSpanScansBounded(t)
	require.LessOrEqual(t, archive.spans, spanCap)
	if err == nil {
		require.Positive(t, archive.spans)
	}
}

// TestTraceUnderTheSpanCapIsFullyReadable keeps a trace smaller than MaxTraceSize
// readable, with every stored span returned.
func TestTraceUnderTheSpanCapIsFullyReadable(t *testing.T) {
	const n = 2
	h := newSpanLoadHarness(t, n)
	h.resetScans()

	rr := h.get("/api/v3/traces/" + attackTraceHex)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, n, h.session.scans())
	require.Equal(t, n, responseSpanCount(t, rr))
}

type spanLoadHarness struct {
	session  *memSession
	reader   tracestore.Reader
	qs       *querysvc.QueryService
	mux      *http.ServeMux
	traceID  pcommon.TraceID
	spanTime time.Time
}

func newSpanLoadHarness(t *testing.T, spans int) *spanLoadHarness {
	t.Helper()
	session := newMemSession()
	logger := zap.NewNop()
	metricsFactory := metricstest.NewFactory(0)
	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() {
		require.NoError(t, tp.Shutdown(context.Background()))
	})

	writer, err := casstore.NewTraceWriter(session, 0, metricsFactory, logger)
	require.NoError(t, err)
	core, err := spanstore.NewSpanReader(session, metricsFactory, logger, tp.Tracer("test"))
	require.NoError(t, err)
	reader := tracestoremetrics.NewReaderDecorator(casstore.NewTraceReader(core), metricsFactory)

	var traceID pcommon.TraceID
	traceID[7] = 1
	traceID[15] = 2
	spanTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := 1; i <= spans; i++ {
		td := oneSpan(traceID, i, spanTime)
		require.NoError(t, writer.WriteTraces(t.Context(), sanitizer.Sanitize(td)))
	}
	require.Equal(t, spans, session.spanRows(dbmodel.TraceID(traceID)),
		"each exported span must be its own traces row")

	qs := querysvc.NewQueryService(reader, nil, querysvc.QueryServiceOptions{MaxTraceSize: spanCap})
	mux := http.NewServeMux()
	(&apiv3.HTTPGateway{QueryService: qs, Logger: logger}).RegisterRoutes(mux)
	return &spanLoadHarness{
		session:  session,
		reader:   reader,
		qs:       qs,
		mux:      mux,
		traceID:  traceID,
		spanTime: spanTime,
	}
}

func oneSpan(traceID pcommon.TraceID, spanNum int, spanTime time.Time) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, serviceName)
	sp := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	sp.SetTraceID(traceID)
	var spanID pcommon.SpanID
	spanID[7] = byte(spanNum)
	sp.SetSpanID(spanID)
	sp.SetName(fmt.Sprintf("op-%d", spanNum))
	sp.SetStartTimestamp(pcommon.NewTimestampFromTime(spanTime))
	sp.SetEndTimestamp(pcommon.NewTimestampFromTime(spanTime.Add(time.Millisecond)))
	return td
}

func (h *spanLoadHarness) resetScans() {
	h.session.resetScans()
}

func (h *spanLoadHarness) get(path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rr := httptest.NewRecorder()
	h.mux.ServeHTTP(rr, req)
	return rr
}

func (h *spanLoadHarness) searchQuery() url.Values {
	q := url.Values{}
	q.Set("query.serviceName", serviceName)
	q.Set("query.startTimeMin", h.spanTime.Add(-time.Hour).Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", h.spanTime.Add(time.Hour).Format(time.RFC3339Nano))
	q.Set("query.searchDepth", "20")
	return q
}

func (h *spanLoadHarness) requireSpanScansBounded(t *testing.T) {
	t.Helper()
	scans := h.session.scans()
	if scans == 0 && !h.session.sawSpanCount() {
		t.Fatalf("trace read scanned no span rows (stored %d); the query did not reach the traces table", storedSpans)
	}
	require.LessOrEqualf(t, scans, maxSpanScans,
		"traces-table scan returned %d span rows before the query finished; MaxTraceSize is %d",
		scans, spanCap)
}

func responseSpanCount(t *testing.T, rr *httptest.ResponseRecorder) int {
	t.Helper()
	body := rr.Body.String()
	// Operation names are unique per exported span. Quotes keep op-1 from matching op-10.
	n := 0
	for i := 1; i <= storedSpans; i++ {
		if strings.Contains(body, fmt.Sprintf("\"op-%d\"", i)) {
			n++
		}
	}
	return n
}

type captureArchive struct {
	spans int
}

func (c *captureArchive) WriteTraces(_ context.Context, td ptrace.Traces) error {
	c.spans += td.SpanCount()
	return nil
}

// memSession is the Cassandra session the product wraps around gocql. Iter.Scan
// returns every row of the result set, one per call, and only stops at the end.
// A LIMIT in the statement is honored. A page size is not a cap on the total:
// the driver fetches the next page from inside Scan. Rows are kept per
// (trace_id, span_id, span_hash), matching the traces primary key, so two
// exports with different span ids are two rows.
type memSession struct {
	mu           sync.Mutex
	spans        map[dbmodel.TraceID][]dbmodel.Span
	serviceIndex []serviceIndexRow
	traceScans   int
	spanCounted  bool
}

type serviceIndexRow struct {
	service string
	start   int64
	traceID dbmodel.TraceID
}

func newMemSession() *memSession {
	return &memSession{spans: map[dbmodel.TraceID][]dbmodel.Span{}}
}

func (s *memSession) Query(stmt string, values ...any) cassandra.Query {
	return &memQuery{session: s, stmt: stmt, values: values}
}

func (*memSession) Close() {}

func (s *memSession) scans() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.traceScans
}

func (s *memSession) resetScans() {
	s.mu.Lock()
	s.traceScans = 0
	s.spanCounted = false
	s.mu.Unlock()
}

func (s *memSession) sawSpanCount() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spanCounted
}

func (s *memSession) spanRows(id dbmodel.TraceID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.spans[id])
}

func (s *memSession) insertSpan(values []any) {
	if len(values) != 12 {
		return
	}
	traceID, ok := values[0].(dbmodel.TraceID)
	spanID, ok1 := values[1].(int64)
	spanHash, ok2 := values[2].(int64)
	parentID, ok3 := values[3].(int64)
	operation, ok4 := values[4].(string)
	flags, ok5 := values[5].(int32)
	start, ok6 := values[6].(int64)
	duration, ok7 := values[7].(int64)
	tags, ok8 := values[8].([]dbmodel.KeyValue)
	logs, ok9 := values[9].([]dbmodel.Log)
	refs, ok10 := values[10].([]dbmodel.SpanRef)
	process, ok11 := values[11].(dbmodel.Process)
	if !ok || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 || !ok11 {
		return
	}
	span := dbmodel.Span{
		TraceID:       traceID,
		SpanID:        spanID,
		SpanHash:      spanHash,
		ParentID:      parentID,
		OperationName: operation,
		Flags:         flags,
		StartTime:     start,
		Duration:      duration,
		Tags:          tags,
		Logs:          logs,
		Refs:          refs,
		Process:       process,
		ServiceName:   process.ServiceName,
	}
	s.mu.Lock()
	s.spans[span.TraceID] = append(s.spans[span.TraceID], span)
	s.mu.Unlock()
}

func (s *memSession) insertService(values []any) {
	if len(values) != 4 {
		return
	}
	service, ok := values[0].(string)
	start, ok1 := values[2].(int64)
	traceID, ok2 := values[3].(dbmodel.TraceID)
	if !ok || !ok1 || !ok2 {
		return
	}
	s.mu.Lock()
	s.serviceIndex = append(s.serviceIndex, serviceIndexRow{
		service: service,
		start:   start,
		traceID: traceID,
	})
	s.mu.Unlock()
}

func (s *memSession) traceRows(stmt string, values []any) []dbmodel.Span {
	if len(values) == 0 {
		return nil
	}
	id, ok := values[0].(dbmodel.TraceID)
	if !ok {
		return nil
	}
	s.mu.Lock()
	rows := append([]dbmodel.Span(nil), s.spans[id]...)
	s.mu.Unlock()
	if n, limited := statementLimit(stmt, values); limited && n < len(rows) {
		if n < 0 {
			n = 0
		}
		rows = rows[:n]
	}
	return rows
}

func (s *memSession) serviceTraceIDs(stmt string, values []any) []dbmodel.TraceID {
	if len(values) < 3 {
		return nil
	}
	service, ok := values[0].(string)
	minStart, ok1 := anyInt64(values[1])
	maxStart, ok2 := anyInt64(values[2])
	if !ok || !ok1 || !ok2 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []dbmodel.TraceID
	for _, row := range s.serviceIndex {
		if row.service == service && row.start > minStart && row.start < maxStart {
			ids = append(ids, row.traceID)
		}
	}
	if n, limited := statementLimit(stmt, values); limited && n < len(ids) {
		if n < 0 {
			n = 0
		}
		ids = ids[:n]
	}
	return ids
}

func (s *memSession) noteSpanScan() {
	s.mu.Lock()
	s.traceScans++
	s.mu.Unlock()
}

func (s *memSession) noteSpanCount() {
	s.mu.Lock()
	s.spanCounted = true
	s.mu.Unlock()
}

type memQuery struct {
	session *memSession
	stmt    string
	values  []any
}

func (q *memQuery) Exec() error {
	lower := strings.ToLower(q.stmt)
	switch {
	case strings.Contains(lower, "into traces("):
		q.session.insertSpan(q.values)
	case strings.Contains(lower, "into service_name_index"):
		q.session.insertService(q.values)
	}
	return nil
}

func (*memQuery) ScanCAS(...any) (bool, error) {
	return false, fmt.Errorf("unsupported")
}

func (q *memQuery) Iter() cassandra.Iterator {
	lower := strings.ToLower(q.stmt)
	switch {
	case strings.Contains(lower, "count(") && strings.Contains(lower, "from traces"):
		q.session.noteSpanCount()
		return &countIter{n: len(q.session.traceRows(q.stmt, q.values))}
	case strings.Contains(lower, "from traces"):
		return &spanIter{session: q.session, rows: q.session.traceRows(q.stmt, q.values)}
	case strings.Contains(lower, "from service_name_index"):
		return &idIter{ids: q.session.serviceTraceIDs(q.stmt, q.values)}
	default:
		return emptyIter{}
	}
}

func (q *memQuery) Bind(v ...any) cassandra.Query {
	nq := *q
	nq.values = v
	return &nq
}

func (q *memQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *memQuery) PageSize(int) cassandra.Query { return q }

func (q *memQuery) String() string { return q.stmt }

type emptyIter struct{}

func (emptyIter) Scan(...any) bool { return false }

func (emptyIter) Close() error { return nil }

type spanIter struct {
	session *memSession
	rows    []dbmodel.Span
	pos     int
}

func (it *spanIter) Scan(dest ...any) bool {
	if it.pos >= len(it.rows) {
		return false
	}
	if len(dest) != 11 {
		return false
	}
	span := it.rows[it.pos]
	it.pos++
	traceID, ok := dest[0].(*dbmodel.TraceID)
	spanID, ok1 := dest[1].(*int64)
	parentID, ok2 := dest[2].(*int64)
	operation, ok3 := dest[3].(*string)
	flags, ok4 := dest[4].(*int32)
	start, ok5 := dest[5].(*int64)
	duration, ok6 := dest[6].(*int64)
	tags, ok7 := dest[7].(*[]dbmodel.KeyValue)
	logs, ok8 := dest[8].(*[]dbmodel.Log)
	refs, ok9 := dest[9].(*[]dbmodel.SpanRef)
	process, ok10 := dest[10].(*dbmodel.Process)
	if !ok || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 {
		return false
	}
	it.session.noteSpanScan()
	*traceID = span.TraceID
	*spanID = span.SpanID
	*parentID = span.ParentID
	*operation = span.OperationName
	*flags = span.Flags
	*start = span.StartTime
	*duration = span.Duration
	*tags = span.Tags
	*logs = span.Logs
	*refs = span.Refs
	*process = span.Process
	return true
}

func (*spanIter) Close() error { return nil }

type idIter struct {
	ids []dbmodel.TraceID
	pos int
}

func (it *idIter) Scan(dest ...any) bool {
	if it.pos >= len(it.ids) {
		return false
	}
	if len(dest) != 1 {
		return false
	}
	id := it.ids[it.pos]
	it.pos++
	out, ok := dest[0].(*dbmodel.TraceID)
	if !ok {
		return false
	}
	*out = id
	return true
}

func (*idIter) Close() error { return nil }

type countIter struct {
	n    int
	done bool
}

func (it *countIter) Scan(dest ...any) bool {
	if it.done {
		return false
	}
	if len(dest) != 1 {
		return false
	}
	it.done = true
	switch d := dest[0].(type) {
	case *int:
		*d = it.n
	case *int64:
		*d = int64(it.n)
	default:
		return false
	}
	return true
}

func (*countIter) Close() error { return nil }

func statementLimit(stmt string, values []any) (int, bool) {
	upper := strings.ToUpper(stmt)
	idx := strings.LastIndex(upper, "LIMIT")
	if idx < 0 {
		return 0, false
	}
	rest := strings.TrimSpace(stmt[idx+len("LIMIT"):])
	if strings.HasPrefix(rest, "?") {
		n := strings.Count(stmt[:idx], "?")
		if n >= len(values) {
			return 0, false
		}
		limit, ok := asInt(values[n])
		return limit, ok
	}
	limit := 0
	saw := false
	for _, r := range rest {
		if r < '0' || r > '9' {
			break
		}
		saw = true
		limit = limit*10 + int(r-'0')
	}
	return limit, saw
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	default:
		return 0, false
	}
}

func anyInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case uint64:
		return int64(n), true
	case uint32:
		return int64(n), true
	default:
		return 0, false
	}
}
