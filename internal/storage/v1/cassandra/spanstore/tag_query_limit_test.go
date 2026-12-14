// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// maxTagPredicates is the most tag predicates one Cassandra trace search may
// turn into tag_index reads. Each predicate is its own read of up to
// searchDepth*limitMultiple rows, and a search depth of MaxSearchDepth therefore
// asks for 30000 rows per predicate. Anything above this cap fans out into
// thousands of reads and, when every result set is kept until the final
// intersection, holds them all at once.
const maxTagPredicates = 32

// tagQueryScript counts tag_index reads and supplies the trace IDs each read returns.
type tagQueryScript struct {
	queries int
	rows    int
	idsFor  func(queryIndex int) []dbmodel.TraceID
}

func (s *tagQueryScript) install(session *mocks.Session) {
	query := &mocks.Query{}
	query.On("PageSize", mock.Anything).Return(query)
	query.On("Iter").Return(func() cassandra.Iterator {
		return traceIDIterator(s.nextIDs())
	})
	session.On("Query", queryByTag, mock.Anything).Run(func(mock.Arguments) {
		s.queries++
	}).Return(query)
}

func (s *tagQueryScript) nextIDs() []dbmodel.TraceID {
	if s.idsFor == nil {
		return nil
	}
	ids := s.idsFor(s.queries)
	s.rows += len(ids)
	return ids
}

func traceIDIterator(ids []dbmodel.TraceID) cassandra.Iterator {
	pending := append([]dbmodel.TraceID(nil), ids...)
	iter := &mocks.Iterator{}
	iter.On("Scan", mock.Anything).Return(func(dest ...any) bool {
		if len(pending) == 0 {
			return false
		}
		id := pending[0]
		pending = pending[1:]
		for _, value := range dest {
			if ptr, ok := value.(*dbmodel.TraceID); ok {
				*ptr = id
			}
		}
		return true
	})
	iter.On("Close").Return(nil)
	return iter
}

func tagAttributes(n int) pcommon.Map {
	attrs := pcommon.NewMap()
	attrs.EnsureCapacity(n)
	for i := 0; i < n; i++ {
		attrs.PutStr(fmt.Sprintf("k%04d", i), "v")
	}
	return attrs
}

func tagSearch(n int) *tracestore.TraceQueryParams {
	return &tracestore.TraceQueryParams{
		ServiceName:  "frontend",
		StartTimeMin: time.Unix(1_700_000_000, 0).UTC(),
		StartTimeMax: time.Unix(1_700_003_600, 0).UTC(),
		SearchDepth:  tracestore.MaxSearchDepth,
		Attributes:   tagAttributes(n),
	}
}

func traceIDAt(n int) dbmodel.TraceID {
	var id dbmodel.TraceID
	id[14] = byte(n >> 8)
	id[15] = byte(n)
	return id
}

func installOperationQuery(t *testing.T, session *mocks.Session, id dbmodel.TraceID) {
	t.Helper()
	query := &mocks.Query{}
	query.On("PageSize", mock.Anything).Return(query)
	query.On("Iter").Return(traceIDIterator([]dbmodel.TraceID{id}))
	session.On("Query", queryByServiceAndOperationName, mock.Anything).Return(query)
}

// TestTagSearchAppliesEveryPredicateUnderTheCap locks the legitimate case: a
// search at the cap still reads every predicate, and two predicates that share
// a trace ID still return it. A fix that refuses every tag search, or that
// stops after the first hit, fails here.
func TestTagSearchAppliesEveryPredicateUnderTheCap(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		shared := traceIDAt(1)
		script := &tagQueryScript{idsFor: func(int) []dbmodel.TraceID {
			return []dbmodel.TraceID{shared}
		}}
		script.install(r.session)

		got, err := r.reader.FindTraceIDs(context.Background(), tagSearch(2))
		require.NoError(t, err)
		require.Equal(t, []dbmodel.TraceID{shared}, got)
		require.Equal(t, 2, script.queries)
	})
}

// TestTagSearchBoundsTheIndexFanout is the uncapped case: one search with
// thousands of tag predicates must not issue one tag_index read each. The
// reader stops at maxTagPredicates even when every predicate stays in the
// running intersection, so truncating the query or rejecting it are both
// acceptable here. Issuing the full fan-out is not.
func TestTagSearchBoundsTheIndexFanout(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		shared := traceIDAt(1)
		script := &tagQueryScript{idsFor: func(int) []dbmodel.TraceID {
			return []dbmodel.TraceID{shared}
		}}
		script.install(r.session)

		_, err := r.reader.FindTraceIDs(context.Background(), tagSearch(2000))
		if err != nil {
			require.Error(t, err)
		}
		require.LessOrEqual(t, script.queries, maxTagPredicates)
	})
}

// TestTagSearchIntersectsEachTagResultAsItArrives is the retention case. The
// predicates are pairwise disjoint, so the intersection is empty after the
// second read. A reader that appends every result set and intersects only
// after the loop still issues one read per predicate and holds every set.
// Intersecting as each read returns stops there, and the rows already scanned
// are only those two result sets.
func TestTagSearchIntersectsEachTagResultAsItArrives(t *testing.T) {
	const predicates = 20
	run := func(t *testing.T, operation bool) {
		t.Helper()
		withSpanReader(t, func(r *spanReaderTest) {
			script := &tagQueryScript{idsFor: func(queryIndex int) []dbmodel.TraceID {
				return []dbmodel.TraceID{traceIDAt(queryIndex + 1)}
			}}
			script.install(r.session)
			query := tagSearch(predicates)
			if operation {
				query.OperationName = "GET /cart"
				installOperationQuery(t, r.session, traceIDAt(1))
			}

			got, err := r.reader.FindTraceIDs(context.Background(), query)
			require.NoError(t, err)
			require.Empty(t, got)
			require.LessOrEqual(t, script.queries, 2)
			require.LessOrEqual(t, script.rows, 2)
		})
	}
	t.Run("tags only", func(t *testing.T) { run(t, false) })
	t.Run("operation and tags", func(t *testing.T) { run(t, true) })
}

// TestFindTracesUsesTheBoundedTagSearch covers the trace-loading path. It calls
// the same tag fan-out and, with disjoint predicates, must not go on to read a
// trace body for every predicate's private hit.
func TestFindTracesUsesTheBoundedTagSearch(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		script := &tagQueryScript{idsFor: func(queryIndex int) []dbmodel.TraceID {
			return []dbmodel.TraceID{traceIDAt(queryIndex + 1)}
		}}
		script.install(r.session)

		var traces []dbmodel.Trace
		var err error
		for trace, traceErr := range r.reader.FindTraces(context.Background(), tagSearch(20)) {
			if traceErr != nil {
				err = traceErr
				break
			}
			traces = append(traces, trace)
		}
		require.NoError(t, err)
		require.Empty(t, traces)
		require.LessOrEqual(t, script.queries, 2)
	})
}
