// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func TestUnsupportedSpanSearch_FindSpans(t *testing.T) {
	iterations := 0
	for batch, err := range (UnsupportedSpanSearch{}).FindSpans(context.Background(), SpanQueryParams{}) {
		iterations++
		assert.Equal(t, PageChunk[ptrace.Traces]{}, batch)
		require.ErrorIs(t, err, errors.ErrUnsupported)
	}
	assert.Equal(t, 1, iterations, "expected exactly one yield carrying ErrUnsupported")
}

func TestTraceQueryParams_ReplacePaginationWithDepth(t *testing.T) {
	t.Run("no pagination is returned unchanged", func(t *testing.T) {
		query := TraceQueryParams{ServiceName: "svc", SearchDepth: 7}
		got, err := query.ReplacePaginationWithDepth()
		require.NoError(t, err)
		assert.Equal(t, query, got)
	})
	t.Run("page size becomes the depth", func(t *testing.T) {
		query := TraceQueryParams{ServiceName: "svc", Pagination: &Pagination{PageSize: 3}}
		got, err := query.ReplacePaginationWithDepth()
		require.NoError(t, err)
		assert.Equal(t, TraceQueryParams{ServiceName: "svc", SearchDepth: 3}, got)
	})
	t.Run("a token is refused", func(t *testing.T) {
		query := TraceQueryParams{Pagination: &Pagination{PageSize: 3, PageToken: "t"}}
		_, err := query.ReplacePaginationWithDepth()
		require.ErrorIs(t, err, ErrPaginationUnsupported)
		assert.ErrorContains(t, err, "do not page yet")
	})
}

func TestDistinctTraceParams(t *testing.T) {
	first := GetTraceParams{TraceID: pcommon.TraceID{1}, Start: time.Unix(1, 0), End: time.Unix(2, 0)}
	second := GetTraceParams{TraceID: pcommon.TraceID{2}}
	got, err := DistinctTraceParams([]GetTraceParams{
		first,
		{TraceID: pcommon.TraceID{1}, Start: time.Unix(5, 0), End: time.Unix(6, 0)},
		second,
		first,
	})
	require.NoError(t, err)
	assert.Equal(t, []GetTraceParams{first, second}, got)
}

func TestDistinctTraceParams_RefusesMoreThanMaxSearchDepth(t *testing.T) {
	_, err := DistinctTraceParams(make([]GetTraceParams, MaxSearchDepth))
	require.NoError(t, err)

	_, err = DistinctTraceParams(make([]GetTraceParams, MaxSearchDepth+1))
	require.ErrorIs(t, err, ErrTooManyTraceIDs)
	require.ErrorIs(t, err, ErrInvalidQuery)
}
