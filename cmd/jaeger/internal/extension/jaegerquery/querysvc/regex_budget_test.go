// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package querysvc

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// expandingRepeat is a short RE2 pattern. Filter finalization accepts it, and
// the memory store then compiles it into a program tens of megabytes larger
// than the text. The query service must refuse it before that compile.
func expandingRepeat() string {
	return "(?:" + strings.Repeat("a", 100) + "){1000}"
}

func nestedNameRegex(pattern string) *expression.Call {
	var b builder.Predicate
	return b.And(b.Span().Name.Exists(), b.Span().Name.Matches(pattern))
}

func memoryQueryService(t *testing.T) *QueryService {
	t.Helper()
	store, err := memory.NewStore(memory.Configuration{MaxTraces: 4}, tenancy.Options{})
	require.NoError(t, err)
	var deps depstore.Reader
	return NewQueryService(store, deps, QueryServiceOptions{})
}

func traceWindow() (time.Time, time.Time) {
	maxT := time.Now().UTC()
	return maxT.Add(-time.Hour), maxT
}

const regexRefusalBudget = 4 << 20

func requireQueryRefused(t *testing.T, err error, elapsed time.Duration, alloc uint64) {
	t.Helper()
	if err == nil || !errors.Is(err, tracestore.ErrFilterInvalid) || alloc > regexRefusalBudget || elapsed > 200*time.Millisecond {
		t.Fatalf("query must refuse the regex as an invalid filter before the store compiles it: err=%v alloc=%d elapsed=%s", err, alloc, elapsed)
	}
}

func TestQueryService_RejectsExpandingRegexp(t *testing.T) {
	ctx := context.Background()
	minT, maxT := traceWindow()
	filter := nestedNameRegex(expandingRepeat())

	t.Run("FindTraces", func(t *testing.T) {
		qs := memoryQueryService(t)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		var err error
		for _, err = range qs.FindTraces(ctx, TraceQueryParams{
			Attributes:   pcommon.NewMap(),
			StartTimeMin: minT,
			StartTimeMax: maxT,
			Filter:       filter,
		}) {
			break
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		requireQueryRefused(t, err, elapsed, after.TotalAlloc-before.TotalAlloc)
	})

	t.Run("FindSpans", func(t *testing.T) {
		qs := memoryQueryService(t)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		var err error
		for _, err = range qs.FindSpans(ctx, SpanQueryParams{
			StartTimeMin: minT,
			StartTimeMax: maxT,
			Filter:       filter,
		}) {
			break
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		requireQueryRefused(t, err, elapsed, after.TotalAlloc-before.TotalAlloc)
	})

	// Memory storage has no native summaries, so this falls through to
	// FindTraceIDs when the request is paginated and to FindTraces otherwise.
	t.Run("FindTraceSummaries", func(t *testing.T) {
		qs := memoryQueryService(t)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		var err error
		for _, err = range qs.FindTraceSummaries(ctx, TraceQueryParams{
			Attributes:   pcommon.NewMap(),
			StartTimeMin: minT,
			StartTimeMax: maxT,
			Filter:       filter,
			Pagination:   &Pagination{PageSize: 1},
		}) {
			break
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		requireQueryRefused(t, err, elapsed, after.TotalAlloc-before.TotalAlloc)
	})
}
