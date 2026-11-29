// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// searchStarts are the start times the randomized stores draw from: few enough that spans tie,
// and spread over both halves of the unsigned range, which the span index reads signed.
var searchStarts = []pcommon.Timestamp{0, 1, 5, 1000, 1 << 62, 1<<63 - 1, 1 << 63, 1<<63 + 7, math.MaxUint64}

var searchWindows = [][2]time.Time{
	{},
	{time.Unix(0, 0), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)},
	{time.Unix(0, 1), time.Unix(0, 1000)},
	{{}, time.Unix(0, 5)},
	{time.Unix(0, 1000), {}},
	{time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC), time.Unix(0, 0)},
	{time.Unix(0, 1000), time.Unix(0, 5)},
	{time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), {}},
	{{}, time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC)},
}

// randomWriter writes batches of spans with colliding IDs and start times, so that traces gain
// spans after they are first written, spans are stored more than once, and the ring buffer
// evicts traces. Every span is named uniquely, so that copies of one span can be told apart.
type randomWriter struct {
	rng  *rand.Rand
	name int
}

func (w *randomWriter) store(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: uint32(1 + w.rng.IntN(10))})
	require.NoError(t, err)
	for range 1 + w.rng.IntN(6) {
		w.write(t, store)
	}
	return store
}

func (w *randomWriter) write(t *testing.T, store *Store) {
	t.Helper()
	rng := w.rng
	td := ptrace.NewTraces()
	for range 1 + rng.IntN(4) {
		rs := td.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", []string{"a", "b"}[rng.IntN(2)])
		for range 1 + rng.IntN(2) {
			spans := rs.ScopeSpans().AppendEmpty().Spans()
			for range rng.IntN(4) {
				span := spans.AppendEmpty()
				span.SetTraceID(pcommon.TraceID{byte(1 + rng.IntN(8))})
				span.SetSpanID(pcommon.SpanID{byte(rng.IntN(3))})
				start := searchStarts[rng.IntN(len(searchStarts))]
				span.SetStartTimestamp(start)
				span.SetEndTimestamp(start + pcommon.Timestamp(rng.IntN(3)) - 1)
				span.SetName(fmt.Sprintf("s%d", w.name))
				w.name++
			}
		}
	}
	require.NoError(t, store.WriteTraces(context.Background(), td))
}

func randomSpanOrder(rng *rand.Rand) []tracestore.SpanSortOrder {
	fields := []string{"startTime", "duration", "traceID", "spanID"}
	rng.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	order := make([]tracestore.SpanSortOrder, rng.IntN(len(fields)+1))
	for i := range order {
		order[i] = tracestore.OrderBySpanField(fields[i], []tracestore.SortDirection{tracestore.SortAscending, tracestore.SortDescending}[rng.IntN(2)])
	}
	return order
}

type expectedMatch struct {
	key  sortingKey
	name string
}

// expectedSpanPage is the page findSpans returned before it learned to select a page while
// visiting: every match collected and stably sorted, then the page cut after the token's cursor.
// It returns the page's span names and whether a page follows.
func expectedSpanPage(t *testing.T, store *Store, query tracestore.SpanQueryParams) ([]string, bool) {
	t.Helper()
	order, err := tracestore.EffectiveSpanOrder(query.OrderBy)
	require.NoError(t, err)
	query.OrderBy = order
	fingerprint, err := query.Fingerprint()
	require.NoError(t, err)
	after, err := cursorOf(query.Pagination.PageToken, fingerprint, func(raw []byte) (cursor[sortingKey], error) {
		return decodeSpanCursor(raw, len(order))
	})
	require.NoError(t, err)
	sorted := expectedMatches(t, store, query)
	selector := pageSelector[expectedMatch, sortingKey]{
		keyOf:   func(m expectedMatch) sortingKey { return m.key },
		compare: compareSortingKeys(order),
		after:   after,
		size:    query.Pagination.PageSize,
	}
	for _, m := range sorted {
		selector.offer(m)
	}
	matches, next := selector.page()
	var names []string
	for _, m := range matches {
		names = append(names, m.name)
	}
	return names, next != nil
}

// expectedSpans is every match of the query sorted the way findSpans sorted them before it
// learned to select a page while visiting: all of them collected, then stably sorted.
func expectedSpans(t *testing.T, store *Store, query tracestore.SpanQueryParams) []string {
	t.Helper()
	order, err := tracestore.EffectiveSpanOrder(query.OrderBy)
	require.NoError(t, err)
	query.OrderBy = order
	var names []string
	for _, m := range expectedMatches(t, store, query) {
		names = append(names, m.name)
	}
	return names
}

func expectedMatches(t *testing.T, store *Store, query tracestore.SpanQueryParams) []expectedMatch {
	t.Helper()
	order := query.OrderBy
	filter, err := prepareFilter(query.Filter)
	require.NoError(t, err)
	type match = expectedMatch
	var matches []match
	tenant := store.getTenant("")
	for i := range tenant.traces {
		entry := &tenant.traces[i]
		if entry.id.IsEmpty() {
			continue
		}
		for _, rs := range entry.trace.ResourceSpans().All() {
			for _, ss := range rs.ScopeSpans().All() {
				for _, span := range ss.Spans().All() {
					if !spanStartsWithin(span, query.StartTimeMin, query.StartTimeMax) ||
						!matchesFilter(filter, rs.Resource(), ss.Scope(), span, rs.SchemaUrl(), ss.SchemaUrl()) {
						continue
					}
					ctx := filterCtx{resource: rs.Resource(), scope: ss.Scope(), span: span}
					matches = append(matches, match{key: makeSortingKey(ctx, order), name: span.Name()})
				}
			}
		}
	}
	compare := compareSortingKeys(order)
	slices.SortStableFunc(matches, func(a, b match) int { return compare(a.key, b.key) })
	return matches
}

func expectedTraceKeys(t *testing.T, store *Store, query tracestore.TraceQueryParams) []traceKey {
	t.Helper()
	filter, err := prepareFilter(query.Filter)
	require.NoError(t, err)
	var keys []traceKey
	traces := store.getTenant("").traces
	for i := range traces {
		entry := &traces[i]
		if entry.id.IsEmpty() {
			continue
		}
		if start, ok := latestMatchingSpanStart(entry.trace, query, filter); ok {
			keys = append(keys, traceKey{startTime: start, traceID: entry.id})
		}
	}
	slices.SortFunc(keys, compareTraceKeys)
	return keys
}

func expectedTraceIDs(t *testing.T, store *Store, query tracestore.TraceQueryParams) []pcommon.TraceID {
	t.Helper()
	var ids []pcommon.TraceID
	for _, k := range expectedTraceKeys(t, store, query) {
		ids = append(ids, k.traceID)
	}
	return ids
}

// expectedTracePage is expectedSpanPage for a trace search.
func expectedTracePage(t *testing.T, store *Store, query tracestore.TraceQueryParams) ([]pcommon.TraceID, bool) {
	t.Helper()
	fingerprint, err := query.Fingerprint()
	require.NoError(t, err)
	after, err := cursorOf(query.Pagination.PageToken, fingerprint, decodeTraceCursor)
	require.NoError(t, err)
	selector := pageSelector[traceKey, traceKey]{
		keyOf:   func(k traceKey) traceKey { return k },
		compare: compareTraceKeys,
		after:   after,
		size:    query.Pagination.PageSize,
	}
	for _, k := range expectedTraceKeys(t, store, query) {
		selector.offer(k)
	}
	keys, next := selector.page()
	var ids []pcommon.TraceID
	for _, k := range keys {
		ids = append(ids, k.traceID)
	}
	return ids, next != nil
}

// TestSearchPagesMatchAFullSort pins that selecting each page while visiting the spans, through
// the span index or past the traces the bounds rule out, returns over all its pages exactly the
// matches a full sort orders, for every order, time range and page size.
func TestSearchPagesMatchAFullSort(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	writer := &randomWriter{rng: rng}
	for round := range 600 {
		store := writer.store(t)
		window := searchWindows[rng.IntN(len(searchWindows))]
		var filter *expression.Call
		service := ""
		if rng.IntN(4) == 0 {
			filter = p.Resource().Service.Eq("a")
			service = "a"
		}
		pageSize := uint32(1 + rng.IntN(4))

		spanQuery := tracestore.SpanQueryParams{
			StartTimeMin: window[0],
			StartTimeMax: window[1],
			Filter:       filter,
			OrderBy:      randomSpanOrder(rng),
			Pagination:   tracestore.Pagination{PageSize: pageSize},
		}
		want := expectedSpans(t, store, spanQuery)
		var got []string
		for range len(want) + 2 {
			chunk, err := findSpansPage(t, store, spanQuery)
			require.NoError(t, err)
			require.LessOrEqual(t, chunk.Results.SpanCount(), int(pageSize))
			got = append(got, spanNames(chunk.Results)...)
			if chunk.NextPageToken == "" {
				break
			}
			spanQuery.Pagination.PageToken = chunk.NextPageToken
		}
		require.Equal(t, want, got, "round %d: spans ordered by %v", round, spanQuery.OrderBy)

		traceQuery := tracestore.TraceQueryParams{
			ServiceName:  service,
			Attributes:   pcommon.NewMap(),
			StartTimeMin: window[0],
			StartTimeMax: window[1],
			Pagination:   &tracestore.Pagination{PageSize: pageSize},
		}
		wantIDs := expectedTraceIDs(t, store, traceQuery)
		var gotIDs []pcommon.TraceID
		for range len(wantIDs) + 2 {
			chunk, err := findTraceIDsPage(t, store, traceQuery)
			require.NoError(t, err)
			require.LessOrEqual(t, len(chunk.Results), int(pageSize))
			for _, found := range chunk.Results {
				gotIDs = append(gotIDs, found.TraceID)
			}
			if chunk.NextPageToken == "" {
				break
			}
			traceQuery.Pagination.PageToken = chunk.NextPageToken
		}
		require.Equal(t, wantIDs, gotIDs, "round %d: traces", round)
	}
}

// TestSearchPagesMatchAFullSortAcrossWrites pins the same for each page of a search whose store
// gains spans, gains copies of spans, and evicts traces between its pages: each page is the one a
// full sort of the store as it then is gives after the page's cursor.
func TestSearchPagesMatchAFullSortAcrossWrites(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	writer := &randomWriter{rng: rng}
	for round := range 400 {
		store := writer.store(t)
		window := searchWindows[rng.IntN(len(searchWindows))]
		pageSize := uint32(1 + rng.IntN(3))
		spanQuery := tracestore.SpanQueryParams{
			StartTimeMin: window[0],
			StartTimeMax: window[1],
			OrderBy:      randomSpanOrder(rng),
			Pagination:   tracestore.Pagination{PageSize: pageSize},
		}
		traceQuery := tracestore.TraceQueryParams{
			Attributes:   pcommon.NewMap(),
			StartTimeMin: window[0],
			StartTimeMax: window[1],
			Pagination:   &tracestore.Pagination{PageSize: pageSize},
		}
		spansDone, tracesDone := false, false
		for page := 0; page < 8 && (!spansDone || !tracesDone); page++ {
			if page > 0 {
				writer.write(t, store)
			}
			if !spansDone {
				want, more := expectedSpanPage(t, store, spanQuery)
				chunk, err := findSpansPage(t, store, spanQuery)
				require.NoError(t, err)
				require.Equal(t, want, spanNames(chunk.Results), "round %d page %d: spans ordered by %v", round, page, spanQuery.OrderBy)
				require.Equal(t, more, chunk.NextPageToken != "", "round %d page %d", round, page)
				spanQuery.Pagination.PageToken = chunk.NextPageToken
				spansDone = !more
			}
			if !tracesDone {
				want, more := expectedTracePage(t, store, traceQuery)
				chunk, err := findTraceIDsPage(t, store, traceQuery)
				require.NoError(t, err)
				var got []pcommon.TraceID
				for _, found := range chunk.Results {
					got = append(got, found.TraceID)
				}
				require.Equal(t, want, got, "round %d page %d: traces", round, page)
				require.Equal(t, more, chunk.NextPageToken != "", "round %d page %d", round, page)
				traceQuery.Pagination.PageToken = chunk.NextPageToken
				tracesDone = !more
			}
		}
	}
}

// TestSpanIndexKeepsEntriesInOrder pins that the index visits what it holds in order from any
// starting point, across block splits and removals, with the spans of one trace that start
// together visited in the order they were written whichever way it goes.
func TestSpanIndexKeepsEntriesInOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	var index spanIndex
	var held []spanEntry
	random := func() spanEntry {
		return spanEntry{
			start:    int64(rng.IntN(50)) - 25,
			slot:     int32(rng.IntN(4)),
			resource: int32(rng.IntN(3)),
			scope:    int32(rng.IntN(2)),
			span:     int32(rng.IntN(3000)),
		}
	}
	for range 5 * spanIndexBlockSize {
		e := random()
		if slices.Contains(held, e) {
			continue
		}
		index.insert(e)
		held = append(held, e)
	}
	require.Greater(t, len(index.blocks), 1, "the index split its blocks")
	for i := 0; i < len(held); i += 2 {
		index.remove(held[i])
	}
	index.remove(spanEntry{start: 1000})
	index.remove(spanEntry{start: 0, slot: 1, span: -1})
	var kept []spanEntry
	for i := 1; i < len(held); i += 2 {
		kept = append(kept, held[i])
	}
	slices.SortFunc(kept, compareSpanEntries)

	for _, from := range []int64{math.MinInt64, -26, -3, 0, 7, 24, math.MaxInt64} {
		var ascending []spanEntry
		index.ascend(from, func(e spanEntry) bool {
			ascending = append(ascending, e)
			return true
		})
		var want []spanEntry
		for _, e := range kept {
			if e.start >= from {
				want = append(want, e)
			}
		}
		assert.Equal(t, want, ascending, "ascend from %d", from)

		var descending []spanEntry
		index.descend(from, func(e spanEntry) bool {
			descending = append(descending, e)
			return true
		})
		want = nil
		for _, e := range kept {
			if e.start <= from {
				want = append(want, e)
			}
		}
		slices.SortStableFunc(want, func(a, b spanEntry) int {
			if a.start != b.start || a.slot != b.slot {
				return -compareSpanEntries(a, b)
			}
			return 0
		})
		assert.Equal(t, want, descending, "descend from %d", from)
	}

	var visited int
	index.descend(math.MaxInt64, func(spanEntry) bool { visited++; return visited < 3 })
	assert.Equal(t, 3, visited, "descend stops when visit returns false")
	visited = 0
	index.ascend(math.MinInt64, func(spanEntry) bool { visited++; return false })
	assert.Equal(t, 1, visited, "ascend stops when visit returns false")

	for _, e := range kept {
		index.remove(e)
	}
	assert.Empty(t, index.blocks)
	index.descend(0, func(spanEntry) bool { t.Fatal("an empty index visits nothing"); return false })
}

func TestSpanIndexDescendStopsInsideARun(t *testing.T) {
	var index spanIndex
	for i := range 12 {
		index.insert(spanEntry{start: 5, slot: 1, span: int32(i)})
	}
	index.insert(spanEntry{start: 4, slot: 1})
	var spans []int32
	index.descend(5, func(e spanEntry) bool {
		spans = append(spans, e.span)
		return len(spans) < 10
	})
	assert.Equal(t, []int32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, spans)
}

func TestStartRange(t *testing.T) {
	far := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	ancient := time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name            string
		min, max        time.Time
		least, greatest int64
		ok              bool
	}{
		{name: "unbounded", least: math.MinInt64, greatest: math.MaxInt64, ok: true},
		{name: "beyond what a span can hold", min: ancient, max: far, least: math.MinInt64, greatest: math.MaxInt64, ok: true},
		{name: "within", min: time.Unix(0, -3), max: time.Unix(0, 9), least: -3, greatest: 9, ok: true},
		{name: "starts after every span", min: far, ok: false},
		{name: "ends before every span", max: ancient, ok: false},
		{name: "reversed", min: time.Unix(0, 9), max: time.Unix(0, 3), least: 9, greatest: 3, ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			least, greatest, ok := startRange(tc.min, tc.max)
			assert.Equal(t, tc.ok, ok)
			if tc.ok {
				assert.Equal(t, tc.least, least)
				assert.Equal(t, tc.greatest, greatest)
			}
		})
	}
}

// TestSpanFieldsAgreeWithSortingKeys pins that the fields a search compares without encoding a
// key, and a key decoded back into them, order spans as their sorting keys do.
func TestSpanFieldsAgreeWithSortingKeys(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	randomSpan := func() ptrace.Span {
		span := ptrace.NewSpan()
		span.SetTraceID(pcommon.TraceID{byte(rng.IntN(3)), 15: byte(rng.IntN(2))})
		span.SetSpanID(pcommon.SpanID{byte(rng.IntN(3)), 7: byte(rng.IntN(2))})
		span.SetStartTimestamp(searchStarts[rng.IntN(len(searchStarts))])
		span.SetEndTimestamp(searchStarts[rng.IntN(len(searchStarts))])
		return span
	}
	for range 500 {
		order, err := tracestore.EffectiveSpanOrder(randomSpanOrder(rng))
		require.NoError(t, err)
		terms, ok := fieldOrderOf(order)
		require.True(t, ok)
		a, b := randomSpan(), randomSpan()
		keyA, keyB := makeSortingKey(filterCtx{span: a}, order), makeSortingKey(filterCtx{span: b}, order)
		for i, term := range order {
			assert.Equal(t, encodeSortValue(resolveOperand(term.Expression, filterCtx{span: a})), keyA[i])
		}
		fieldsA, fieldsB := readSpanFields(a), readSpanFields(b)
		assert.Equal(t, compareSortingKeys(order)(keyA, keyB), compareFields(terms, &fieldsA, &fieldsB))
		decoded, ok := decodeSpanFields(keyA, terms)
		require.True(t, ok)
		assert.Zero(t, compareFields(terms, &decoded, &fieldsA))
	}
}

func TestDecodeSpanFieldsRefusesWhatNoSpanEncodesTo(t *testing.T) {
	order, err := tracestore.EffectiveSpanOrder(nil)
	require.NoError(t, err)
	terms, ok := fieldOrderOf(order)
	require.True(t, ok)
	span := ptrace.NewSpan()
	span.SetTraceID(pcommon.TraceID{0xab})
	span.SetSpanID(pcommon.SpanID{0xcd})
	valid := makeSortingKey(filterCtx{span: span}, order)
	replace := func(i int, raw []byte) sortingKey {
		key := slices.Clone(valid)
		key[i] = raw
		return key
	}
	str := func(s string) []byte { return append([]byte{byte(kindString)}, s...) }
	for name, key := range map[string]sortingKey{
		"too few terms":           valid[:2],
		"a start of another kind": replace(0, str("1")),
		"a short start":           replace(0, []byte{byte(kindInt), 1}),
		"an ID of another kind":   replace(1, []byte{byte(kindInt)}),
		"no kind at all":          replace(1, nil),
		"an ID too short":         replace(1, str("ab")),
		"an ID that is not hex":   replace(2, str("zz00000000000000")),
		"an ID in uppercase":      replace(2, str("CD00000000000000")),
		"the zero ID spelled out": replace(2, str("0000000000000000")),
	} {
		_, ok := decodeSpanFields(key, terms)
		assert.False(t, ok, name)
	}
	_, ok = decodeSpanFields(valid, terms)
	assert.True(t, ok)
}

func TestFieldOrderOfRefusesOtherTerms(t *testing.T) {
	for _, term := range []expression.Expression{
		&expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"},
		&expression.FieldRef{Level: expression.LevelResource, Name: expression.ResourceFieldService},
		&expression.FieldRef{Level: expression.LevelSpan, Name: expression.SpanFieldName},
	} {
		_, ok := fieldOrderOf([]tracestore.SpanSortOrder{{Expression: term}})
		assert.False(t, ok)
	}
	var empty spanBounds
	assert.False(t, empty.startsWithin(time.Time{}, time.Time{}), "a trace without spans has none in any range")
	span := ptrace.NewSpan()
	span.SetStartTimestamp(5)
	var bounds spanBounds
	bounds.add(span)
	want := bounds
	bounds.merge(empty)
	assert.Equal(t, want, bounds, "merging no spans changes nothing")
}

// TestFindSpansOrderedByAnAttribute covers a span order a reader is never sent, since
// NormalizeSpanOrder admits only built-in span fields, but that findSpans still serves by visiting
// every trace.
func TestFindSpansOrderedByAnAttribute(t *testing.T) {
	store, err := NewStore(Configuration{MaxTraces: 10})
	require.NoError(t, err)
	td := ptrace.NewTraces()
	spans := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for i, priority := range []int64{2, 3, 1} {
		span := spans.AppendEmpty()
		span.SetTraceID(pcommon.TraceID{byte(i + 1)})
		span.SetName(strconv.FormatInt(priority, 10))
		span.Attributes().PutInt("priority", priority)
	}
	require.NoError(t, store.WriteTraces(context.Background(), td))
	order := []tracestore.SpanSortOrder{{
		Expression: &expression.AttributeRef{Level: expression.LevelSpan, Key: "priority"},
		Direction:  tracestore.SortAscending,
	}}
	var names []string
	var after *cursor[sortingKey]
	for range 4 {
		page, next, err := store.getTenant("").findSpans(tracestore.SpanQueryParams{OrderBy: order, Pagination: tracestore.Pagination{PageSize: 1}}, after)
		require.NoError(t, err)
		names = append(names, spanNames(page)...)
		if next == nil {
			break
		}
		after = next
	}
	assert.Equal(t, []string{"1", "2", "3"}, names)
}
