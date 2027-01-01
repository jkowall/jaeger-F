// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	casdep "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/dependencystore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// The remote storage server forwards DependencyReader.GetDependencies timestamps
// straight to the store. A v2 Cassandra reader behind that server has the same
// unbounded day-list as a query made through jaeger-query, so the window cap
// has to hold here too.
const maxDependencyWindow = 30 * 24 * time.Hour

func TestStorageGetDependenciesRejectsOversizedWindowBeforeQuery(t *testing.T) {
	end := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	testCases := []struct {
		name  string
		start time.Time
	}{
		{
			name:  "largest duration between the two timestamps",
			start: end.Add(time.Duration(math.MinInt64)),
		},
		{
			name:  "one nanosecond over 30 days",
			start: end.Add(-(maxDependencyWindow + time.Nanosecond)),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			handler, queries := newCassandraDependencyHandler(t)
			_, err := handler.GetDependencies(t.Context(), &storage.GetDependenciesRequest{
				StartTime: tc.start,
				EndTime:   end,
			})
			counts := bucketCounts(*queries)
			require.Errorf(t, err, "window ending %s starting %s bucketCounts=%v", end, tc.start, counts)
			require.Empty(t, counts)
		})
	}
}

func TestStorageGetDependenciesAllows30DayWindow(t *testing.T) {
	end := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	handler, queries := newCassandraDependencyHandler(t)
	_, err := handler.GetDependencies(t.Context(), &storage.GetDependenciesRequest{
		StartTime: end.Add(-maxDependencyWindow),
		EndTime:   end,
	})
	require.NoError(t, err)
	require.NotEmpty(t, *queries)
	for _, args := range *queries {
		buckets, ok := args[0].([]time.Time)
		require.True(t, ok)
		require.LessOrEqual(t, len(buckets), 31)
	}
}

func bucketCounts(queries [][]any) []int {
	counts := make([]int, 0, len(queries))
	for _, args := range queries {
		buckets, _ := args[0].([]time.Time)
		counts = append(counts, len(buckets))
	}
	return counts
}

func newCassandraDependencyHandler(t *testing.T) (*Handler, *[][]any) {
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
	return NewHandler(nil, nil, v1adapter.NewDependencyReader(store)), &queries
}
