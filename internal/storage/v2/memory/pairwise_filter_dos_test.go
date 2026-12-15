// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// pairwiseWidth is how many events or links the stall tests put on one span.
// On the unfixed store, comparing one event attribute to itself with
// greater-than walks all pairwiseWidth² pairs while holding the tenant read
// lock, which measured about 450ms at 4000. A linear pass over the same
// span, or a refusal before that walk, finishes in a few milliseconds, so
// pairwiseBudget sits between those two.
const (
	pairwiseWidth  = 4000
	pairwiseBudget = 100 * time.Millisecond
)

type pairwiseSearch int

const (
	searchTraces pairwiseSearch = iota
	searchTraceIDs
	searchTraceIDPage
	searchSpans
)

// TestPairwiseUnboundComparisonDoesNotStallWriters is the spec for the
// unbounded product in anyComparablePair and leafPresentAndNoPairMatches.
// Each case is a comparison whose two operands both expand to every event or
// every link, and whose values are chosen so that no pair satisfies the
// operator early. The search must finish within pairwiseBudget, and a
// WriteTraces started while that search is in progress must acquire the
// tenant write lock within the same budget. Refusing the filter is a passing
// outcome. So is answering it without the product.
//
// Comparisons against a constant, a single-valued span attribute, or a
// predicate bound by some are covered by the tests below and must keep
// working.
func TestPairwiseUnboundComparisonDoesNotStallWriters(t *testing.T) {
	var p builder.Predicate
	events := func(fill func(ptrace.SpanEvent)) func() ptrace.Traces {
		return func() ptrace.Traces {
			return spanWithCollections(1, pairwiseWidth, 0, fill, nil)
		}
	}
	links := func(fill func(ptrace.SpanLink)) func() ptrace.Traces {
		return func() ptrace.Traces {
			return spanWithCollections(1, 0, pairwiseWidth, nil, fill)
		}
	}
	equalEvents := events(func(ev ptrace.SpanEvent) { ev.Attributes().PutInt("n", 1) })
	lowHighEvents := events(func(ev ptrace.SpanEvent) {
		ev.Attributes().PutInt("lo", 1)
		ev.Attributes().PutInt("hi", 2)
	})
	highLowEvents := events(func(ev ptrace.SpanEvent) {
		ev.Attributes().PutInt("big", 5)
		ev.Attributes().PutInt("small", 1)
	})
	equalLinks := links(func(lk ptrace.SpanLink) { lk.Attributes().PutInt("n", 1) })
	lowHighLinks := links(func(lk ptrace.SpanLink) {
		lk.Attributes().PutInt("lo", 1)
		lk.Attributes().PutInt("hi", 2)
	})
	highLowLinks := links(func(lk ptrace.SpanLink) {
		lk.Attributes().PutInt("big", 5)
		lk.Attributes().PutInt("small", 1)
	})
	// Event time equals the span start, so time_since_start is 0 and the two
	// fields never compare equal. Link span IDs are all 0xff and trace IDs are
	// all zero, so those strings never compare equal either.
	timedEvents := events(nil)
	linked := links(nil)
	both := func() ptrace.Traces {
		return spanWithCollections(1, pairwiseWidth, pairwiseWidth,
			func(ev ptrace.SpanEvent) { ev.Attributes().PutInt("n", 1) },
			func(lk ptrace.SpanLink) { lk.Attributes().PutInt("n", 1) },
		)
	}

	// WriteTraces moves spans out of the trace it is given, so each case builds
	// its own. Sharing one ptrace.Traces across cases would leave the later
	// ones searching an empty store.
	cases := []struct {
		name   string
		kind   pairwiseSearch
		filter *expression.Call
		stored func() ptrace.Traces
	}{
		{"event attribute greater than itself", searchTraces, p.Event().Attr("n").Gt(p.Event().Attr("n")), equalEvents},
		{"event attribute less than itself", searchTraces, p.Event().Attr("n").Lt(p.Event().Attr("n")), equalEvents},
		{"event attribute equal to another", searchTraces, p.Event().Attr("lo").Eq(p.Event().Attr("hi")), lowHighEvents},
		{"event attribute not equal to another", searchTraces, p.Event().Attr("lo").Ne(p.Event().Attr("hi")), lowHighEvents},
		{"event attribute greater or equal to another", searchTraces, p.Event().Attr("lo").Gte(p.Event().Attr("hi")), lowHighEvents},
		{"event attribute less or equal to another", searchTraces, p.Event().Attr("big").Lte(p.Event().Attr("small")), highLowEvents},

		{"link attribute greater than itself", searchTraces, p.Link().Attr("n").Gt(p.Link().Attr("n")), equalLinks},
		{"link attribute less than itself", searchTraces, p.Link().Attr("n").Lt(p.Link().Attr("n")), equalLinks},
		{"link attribute equal to another", searchTraces, p.Link().Attr("lo").Eq(p.Link().Attr("hi")), lowHighLinks},
		{"link attribute not equal to another", searchTraces, p.Link().Attr("lo").Ne(p.Link().Attr("hi")), lowHighLinks},
		{"link attribute greater or equal to another", searchTraces, p.Link().Attr("lo").Gte(p.Link().Attr("hi")), lowHighLinks},
		{"link attribute less or equal to another", searchTraces, p.Link().Attr("big").Lte(p.Link().Attr("small")), highLowLinks},

		{"event name greater than itself", searchTraces, p.Event().Name.Gt(p.Event().Name), equalEvents},
		{"event time less than itself", searchTraces, p.Event().Time.Lt(p.Event().Time), timedEvents},
		{"event time not equal to time since start", searchTraces, p.Event().Time.Ne(p.Event().TimeSinceStart), timedEvents},
		{"link span id greater than itself", searchTraces, p.Link().SpanID.Gt(p.Link().SpanID), linked},
		{"link trace id equal to span id", searchTraces, p.Link().TraceID.Eq(p.Link().SpanID), linked},

		{"event attribute greater than link attribute", searchTraces, p.Event().Attr("n").Gt(p.Link().Attr("n")), both},
		{"not around an event comparison", searchTraces, p.Not(p.Event().Attr("n").Gt(p.Event().Attr("n"))), equalEvents},
		{"and around an event comparison", searchTraces, p.And(p.Span().Name.Eq("op"), p.Event().Attr("n").Gt(p.Event().Attr("n"))), equalEvents},

		{"find trace ids", searchTraceIDs, p.Event().Attr("n").Gt(p.Event().Attr("n")), equalEvents},
		{"find trace ids page", searchTraceIDPage, p.Event().Attr("n").Gt(p.Event().Attr("n")), equalEvents},
		{"find spans", searchSpans, p.Event().Attr("n").Gt(p.Event().Attr("n")), equalEvents},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPairwiseDoesNotStall(t, tc.kind, tc.filter, tc.stored())
		})
	}
}

// TestPairwiseSingleValuedOperandStaysAnswerable keeps the uncorrelated
// reading for an operand that does not itself expand to every element: a
// constant, or one span attribute. Those searches must still return a result
// rather than an error, including on a span with pairwiseWidth events.
func TestPairwiseSingleValuedOperandStaysAnswerable(t *testing.T) {
	var p builder.Predicate
	stored := func() ptrace.Traces {
		td := spanWithCollections(1, pairwiseWidth, 0, func(ev ptrace.SpanEvent) {
			ev.Attributes().PutInt("n", 1)
		}, nil)
		td.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Attributes().PutInt("limit", 5)
		return td
	}

	t.Run("greater than a smaller constant", func(t *testing.T) {
		matched, err := searchOnce(t, p.Event().Attr("n").Gt(0), stored())
		require.NoError(t, err)
		require.True(t, matched, "1 > 0 holds for an event on the span")
	})
	t.Run("greater than a larger constant", func(t *testing.T) {
		matched, err := searchOnce(t, p.Event().Attr("n").Gt(5), stored())
		require.NoError(t, err)
		require.False(t, matched, "no event attribute is greater than 5")
	})
	t.Run("greater than one span attribute", func(t *testing.T) {
		matched, err := searchOnce(t, p.Event().Attr("n").Gt(p.Span().Attr("limit")), stored())
		require.NoError(t, err)
		require.False(t, matched, "1 is not greater than the span attribute 5")
	})
}

// TestPairwiseSomeStaysPerElement keeps the quantifier that already binds one
// element. some(event, event.n > event.m) reads both attributes from the
// event it is on, so a wide span must still be answered in linear time and
// must not be refused.
func TestPairwiseSomeStaysPerElement(t *testing.T) {
	var p builder.Predicate
	filter := p.Some(p.Event(), p.Event().Attr("n").Gt(p.Event().Attr("m")))

	t.Run("one event satisfies it", func(t *testing.T) {
		stored := spanWithCollections(1, 1, 0, func(ev ptrace.SpanEvent) {
			ev.Attributes().PutInt("n", 3)
			ev.Attributes().PutInt("m", 1)
		}, nil)
		matched, err := searchOnce(t, filter, stored)
		require.NoError(t, err)
		require.True(t, matched)
	})
	t.Run("no event satisfies it", func(t *testing.T) {
		stored := spanWithCollections(1, pairwiseWidth, 0, func(ev ptrace.SpanEvent) {
			ev.Attributes().PutInt("n", 1)
			ev.Attributes().PutInt("m", 1)
		}, nil)
		matched, err := searchOnce(t, filter, stored)
		require.NoError(t, err)
		require.False(t, matched)
	})
}

// TestPairwiseSelfComparisonKeepsAnAnswerOrRefuses allows either outcome for
// a comparison whose both sides expand: the pairwise answer the store gives
// today, or an error from a fix that refuses the shape. A fast wrong answer
// is neither.
func TestPairwiseSelfComparisonKeepsAnAnswerOrRefuses(t *testing.T) {
	var p builder.Predicate
	filter := p.Event().Attr("n").Gt(p.Event().Attr("n"))

	t.Run("a later event is greater", func(t *testing.T) {
		stored := spanWithCollections(1, 2, 0, nil, nil)
		events := stored.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).Events()
		events.At(0).Attributes().PutInt("n", 1)
		events.At(1).Attributes().PutInt("n", 3)
		matched, err := searchOnce(t, filter, stored)
		if err != nil {
			return
		}
		require.True(t, matched, "3 > 1 across two events, or the comparison is refused")
	})
	t.Run("no event is greater", func(t *testing.T) {
		stored := spanWithCollections(1, 2, 0, func(ev ptrace.SpanEvent) {
			ev.Attributes().PutInt("n", 1)
		}, nil)
		matched, err := searchOnce(t, filter, stored)
		if err != nil {
			return
		}
		require.False(t, matched, "1 > 1 matches nothing, or the comparison is refused")
	})
}

func assertPairwiseDoesNotStall(t *testing.T, kind pairwiseSearch, filter *expression.Call, stored ptrace.Traces) {
	t.Helper()
	ctx := context.Background()
	store := newPairwiseStore(t)
	require.NoError(t, store.WriteTraces(ctx, stored))
	tenant := store.perTenant[""]

	done := make(chan struct{})
	var searchErr error
	var searchDur time.Duration
	go func() {
		start := time.Now()
		searchErr = runPairwiseSearch(store, kind, filter)
		searchDur = time.Since(start)
		close(done)
	}()
	defer func() { <-done }()

	deadline := time.Now().Add(time.Second)
	held := false
	for time.Now().Before(deadline) {
		select {
		case <-done:
			requirePairwiseFinished(t, searchErr, searchDur)
			return
		default:
		}
		if tenant.mu.TryLock() {
			tenant.mu.Unlock()
			continue
		}
		held = true
		break
	}
	require.True(t, held, "the search neither finished nor held the tenant lock")

	writeDone := make(chan error, 1)
	writeStart := time.Now()
	go func() {
		writeDone <- store.WriteTraces(ctx, spanWithCollections(2, 0, 0, nil, nil))
	}()
	select {
	case err := <-writeDone:
		require.NoError(t, err)
		require.Less(t, time.Since(writeStart), pairwiseBudget,
			"WriteTraces blocked for %s while the search held the tenant read lock", time.Since(writeStart))
	case <-time.After(pairwiseBudget):
		t.Errorf("WriteTraces was still blocked after %s while the search held the tenant read lock", pairwiseBudget)
	}
	<-done
	requirePairwiseFinished(t, searchErr, searchDur)
}

func requirePairwiseFinished(t *testing.T, err error, elapsed time.Duration) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), "search depth") {
		t.Fatalf("search never evaluated the filter: %v", err)
	}
	require.Less(t, elapsed, pairwiseBudget,
		"filter evaluation took %s; the unbound event or link comparison is still unbounded", elapsed)
}

func searchOnce(t *testing.T, filter *expression.Call, stored ptrace.Traces) (bool, error) {
	t.Helper()
	ctx := context.Background()
	store := newPairwiseStore(t)
	require.NoError(t, store.WriteTraces(ctx, stored))
	start := time.Now()
	var matched bool
	var searchErr error
	for _, err := range store.FindTraces(ctx, tracestore.TraceQueryParams{Filter: filter, SearchDepth: 1}) {
		if err != nil {
			searchErr = err
			break
		}
		matched = true
	}
	require.Less(t, time.Since(start), pairwiseBudget)
	return matched, searchErr
}

func newPairwiseStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 4})
	require.NoError(t, err)
	return store
}

func runPairwiseSearch(store *Store, kind pairwiseSearch, filter *expression.Call) error {
	ctx := context.Background()
	switch kind {
	case searchTraceIDs:
		for _, err := range store.FindTraceIDs(ctx, tracestore.TraceQueryParams{Filter: filter, SearchDepth: 1}) {
			if err != nil {
				return err
			}
		}
	case searchTraceIDPage:
		for _, err := range store.FindTraceIDs(ctx, tracestore.TraceQueryParams{
			Filter:     filter,
			Pagination: &tracestore.Pagination{PageSize: 1},
		}) {
			if err != nil {
				return err
			}
		}
	case searchSpans:
		for _, err := range store.FindSpans(ctx, tracestore.SpanQueryParams{Filter: filter}) {
			if err != nil {
				return err
			}
		}
	default:
		for _, err := range store.FindTraces(ctx, tracestore.TraceQueryParams{Filter: filter, SearchDepth: 1}) {
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func spanWithCollections(
	traceByte byte,
	events, links int,
	fillEvent func(ptrace.SpanEvent),
	fillLink func(ptrace.SpanLink),
) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "checkout")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	var traceID pcommon.TraceID
	traceID[0] = traceByte
	var spanID pcommon.SpanID
	spanID[0] = traceByte
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName("op")
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	for range events {
		ev := span.Events().AppendEmpty()
		ev.SetName("e")
		ev.SetTimestamp(span.StartTimestamp())
		if fillEvent != nil {
			fillEvent(ev)
		}
	}
	var linkSpanID pcommon.SpanID
	for i := range linkSpanID {
		linkSpanID[i] = 0xff
	}
	for range links {
		lk := span.Links().AppendEmpty()
		lk.SetTraceID(pcommon.TraceID{})
		lk.SetSpanID(linkSpanID)
		if fillLink != nil {
			fillLink(lk)
		}
	}
	return td
}
