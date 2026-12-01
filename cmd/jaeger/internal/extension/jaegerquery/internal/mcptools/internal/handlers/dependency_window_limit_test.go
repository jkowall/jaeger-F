// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	casdep "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/dependencystore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// get_service_dependencies parses the caller's start and end and passes
// end.Sub(start) to QueryService.GetDependencies with no window cap. The
// handler is what the MCP tool invokes once a call is admitted.
const maxDependencyWindow = 30 * 24 * time.Hour

func TestMCPGetDependenciesRejectsOversizedWindowBeforeQuery(t *testing.T) {
	end := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	handler, queries := newMCPDependencyHandler(t)
	_, _, err := handler(t.Context(), nil, types.GetDependenciesInput{
		StartTime: end.Add(time.Duration(math.MinInt64)).Format(time.RFC3339),
		EndTime:   end.Format(time.RFC3339),
	})
	counts := bucketCounts(*queries)
	require.Errorf(t, err, "bucketCounts=%v", counts)
	require.Empty(t, counts)
}

func TestMCPGetDependenciesAllows30DayWindow(t *testing.T) {
	end := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	handler, queries := newMCPDependencyHandler(t)
	_, _, err := handler(t.Context(), nil, types.GetDependenciesInput{
		StartTime: end.Add(-maxDependencyWindow).Format(time.RFC3339),
		EndTime:   end.Format(time.RFC3339),
	})
	require.NoError(t, err)
	require.NotEmpty(t, *queries)
	for _, args := range *queries {
		buckets, ok := args[0].([]time.Time)
		require.True(t, ok)
		require.LessOrEqual(t, len(buckets), 31)
	}
}

func newMCPDependencyHandler(t *testing.T) (func(context.Context, any, types.GetDependenciesInput) (any, types.GetDependenciesOutput, error), *[][]any) {
	t.Helper()
	session := &mocks.Session{}
	var queries [][]any
	iter := &mocks.Iterator{}
	iter.On("Scan", mock.Anything).Return(false)
	iter.On("Close").Return(nil)
	query := &mocks.Query{}
	query.On("Consistency", cassandra.One).Return(query)
	query.On("Iter").Return(iter)
	session.On("Query", mock.AnythingOfType("string"), mock.Anything).Run(func(args mock.Arguments) {
		vals, _ := args.Get(1).([]any)
		queries = append(queries, append([]any(nil), vals...))
	}).Return(query)

	store, err := casdep.NewDependencyStore(session, metrics.NullFactory, zap.NewNop(), casdep.V2)
	require.NoError(t, err)
	qs := querysvc.NewQueryService(nil, v1adapter.NewDependencyReader(store), querysvc.QueryServiceOptions{})
	handle := NewGetDependenciesHandler(qs)
	return func(ctx context.Context, _ any, in types.GetDependenciesInput) (any, types.GetDependenciesOutput, error) {
		return handle(ctx, nil, in)
	}, &queries
}

func bucketCounts(queries [][]any) []int {
	counts := make([]int, 0, len(queries))
	for _, args := range queries {
		buckets, _ := args[0].([]time.Time)
		counts = append(counts, len(buckets))
	}
	return counts
}
