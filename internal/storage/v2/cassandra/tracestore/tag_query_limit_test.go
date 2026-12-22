// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	cassspanstore "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// maxTagPredicates matches the cap enforced on the Cassandra span reader.
// The v2 reader is the storage surface the process actually serves: the
// factory wraps a span reader in this type and does not trim tags itself.
const maxTagPredicates = 32

type tagQueryScript struct {
	queries int
	idsFor  func(queryIndex int) []dbmodel.TraceID
}

func (s *tagQueryScript) query() *mocks.Query {
	query := &mocks.Query{}
	query.On("PageSize", mock.Anything).Return(query)
	query.On("Iter").Return(func() cassandra.Iterator {
		return traceIDIterator(s.nextIDs())
	})
	return query
}

func (s *tagQueryScript) nextIDs() []dbmodel.TraceID {
	ids := s.idsFor(s.queries)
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

func newV2Reader(t *testing.T, script *tagQueryScript) *TraceReader {
	t.Helper()
	session := &mocks.Session{}
	schema := &mocks.Query{}
	schema.On("Exec").Return(nil)
	// The span reader probes the operation-names table once, with no bind values,
	// before any search. Tag-index reads are the statements that carry the fan-out.
	session.On("Query", mock.MatchedBy(func(stmt string) bool {
		return strings.Contains(stmt, "tag_index")
	}), mock.Anything).Run(func(mock.Arguments) {
		script.queries++
	}).Return(script.query())
	session.On("Query", mock.Anything).Return(schema)

	reader, err := cassspanstore.NewSpanReader(
		session,
		metricstest.NewFactory(0),
		zap.NewNop(),
		noop.NewTracerProvider().Tracer("test"),
	)
	require.NoError(t, err)
	return NewTraceReader(reader)
}

func tagAttributes(n int) pcommon.Map {
	attrs := pcommon.NewMap()
	attrs.EnsureCapacity(n)
	for i := 0; i < n; i++ {
		attrs.PutStr(fmt.Sprintf("k%04d", i), "v")
	}
	return attrs
}

func tagSearch(n int) tracestore.TraceQueryParams {
	return tracestore.TraceQueryParams{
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

func TestV2FindTraceIDsBoundsTagFanout(t *testing.T) {
	shared := traceIDAt(1)
	script := &tagQueryScript{idsFor: func(int) []dbmodel.TraceID {
		return []dbmodel.TraceID{shared}
	}}
	reader := newV2Reader(t, script)

	var got int
	var err error
	for chunk, chunkErr := range reader.FindTraceIDs(context.Background(), tagSearch(2000)) {
		if chunkErr != nil {
			err = chunkErr
			break
		}
		got += len(chunk.Results)
	}
	if err != nil {
		require.Error(t, err)
	}
	require.LessOrEqual(t, script.queries, maxTagPredicates)
	if err == nil {
		require.LessOrEqual(t, got, maxTagPredicates)
	}
}

func TestV2FindTracesIntersectsTagResultsAsTheyArrive(t *testing.T) {
	script := &tagQueryScript{idsFor: func(queryIndex int) []dbmodel.TraceID {
		return []dbmodel.TraceID{traceIDAt(queryIndex + 1)}
	}}
	reader := newV2Reader(t, script)

	var traces int
	var err error
	for batch, batchErr := range reader.FindTraces(context.Background(), tagSearch(20)) {
		if batchErr != nil {
			err = batchErr
			break
		}
		traces += len(batch)
	}
	require.NoError(t, err)
	require.Zero(t, traces)
	require.LessOrEqual(t, script.queries, 2)
}
