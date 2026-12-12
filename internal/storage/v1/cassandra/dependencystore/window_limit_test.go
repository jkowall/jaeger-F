// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
)

// maxDependencyWindow is the largest lookback a dependency read may accept.
// dependencies_v2 stores one partition per day (tsBucket). GetDependencies
// appends every day in the requested window and binds that slice as the single
// IN list. A lookback is a time.Duration, so the largest window a caller can
// name is about 292 years (one bucket per day, on the order of 1e5 partitions)
// and the driver then marshals every element into one query. Reads must reject
// a window longer than 30 days before building that list or calling Session.Query.
const maxDependencyWindow = 30 * 24 * time.Hour

// dependencyWindowEnd is a fixed instant so the accepted window maps to a
// stable set of UTC midnights. Noon keeps the truncated start on the previous
// calendar day, which is the longer bucket list a 30-day lookback produces.
var dependencyWindowEnd = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

func TestGetDependenciesRejectsLookbackAbove30DaysBeforeQuery(t *testing.T) {
	testCases := []struct {
		name     string
		lookback time.Duration
	}{
		{
			name:     "one nanosecond over the maximum",
			lookback: maxDependencyWindow + time.Nanosecond,
		},
		{
			name:     "largest duration a caller can pass",
			lookback: time.Duration(math.MaxInt64),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			store, queries := newRecordingDependencyStore(t, V2)
			_, err := store.GetDependencies(t.Context(), dependencyWindowEnd, tc.lookback)
			counts := bucketCounts(*queries)
			require.Errorf(t, err, "lookback %s bucketCounts=%v", tc.lookback, counts)
			require.Empty(t, counts)
		})
	}
}

func TestGetDependenciesMaxLookbackDoesNotAllocateOneBucketPerDay(t *testing.T) {
	store, _ := newRecordingDependencyStore(t, V2)
	// Warm the mocks and metrics so the measurement is the read itself.
	_, err := store.GetDependencies(t.Context(), dependencyWindowEnd, time.Hour)
	require.NoError(t, err)

	accepted := allocatedBytes(func() {
		_, readErr := store.GetDependencies(t.Context(), dependencyWindowEnd, maxDependencyWindow)
		require.NoError(t, readErr)
	})
	var rejected error
	oversized := allocatedBytes(func() {
		_, rejected = store.GetDependencies(t.Context(), dependencyWindowEnd, time.Duration(math.MaxInt64))
	})
	// Building one time.Time per day for the maximum duration allocates several
	// megabytes. A rejection that happens after that list exists has already
	// done the work the read was not allowed to do.
	const slack = 256 * 1024
	require.Error(t, rejected)
	require.LessOrEqualf(t, oversized, accepted+slack,
		"max-duration read allocated %d bytes after a %d-byte 30-day read; the day list was built before the call failed",
		oversized, accepted)
}

func TestGetDependenciesAllows30DayLookback(t *testing.T) {
	store, queries := newRecordingDependencyStore(t, V2)
	_, err := store.GetDependencies(t.Context(), dependencyWindowEnd, maxDependencyWindow)
	require.NoError(t, err)
	assertDailyBuckets(t, *queries, expectedBuckets(dependencyWindowEnd, maxDependencyWindow))
}

type recordedQuery struct {
	stmt string
	args []any
}

func newRecordingDependencyStore(t *testing.T, version Version) (*DependencyStore, *[]recordedQuery) {
	t.Helper()
	session := &mocks.Session{}
	var queries []recordedQuery

	iter := &mocks.Iterator{}
	iter.On("Scan", mock.Anything).Return(false)
	iter.On("Close").Return(nil)
	query := &mocks.Query{}
	query.On("Consistency", cassandra.One).Return(query)
	query.On("Iter").Return(iter)
	session.On("Query", mock.AnythingOfType("string"), mock.Anything).Run(func(args mock.Arguments) {
		vals, _ := args.Get(1).([]any)
		queries = append(queries, recordedQuery{
			stmt: args.String(0),
			args: append([]any(nil), vals...),
		})
	}).Return(query)

	store, err := NewDependencyStore(session, metrics.NullFactory, zap.NewNop(), version)
	require.NoError(t, err)
	return store, &queries
}

func bucketCounts(queries []recordedQuery) []int {
	counts := make([]int, 0, len(queries))
	for _, q := range queries {
		if len(q.args) == 0 {
			counts = append(counts, 0)
			continue
		}
		buckets, _ := q.args[0].([]time.Time)
		counts = append(counts, len(buckets))
	}
	return counts
}

func assertDailyBuckets(t *testing.T, queries []recordedQuery, want []time.Time) {
	t.Helper()
	require.NotEmpty(t, queries)
	var got []time.Time
	for _, q := range queries {
		assert.Equal(t, depsSelectStmtV2, q.stmt)
		require.GreaterOrEqual(t, len(q.args), 1)
		buckets, ok := q.args[0].([]time.Time)
		require.Truef(t, ok, "IN argument has type %T", q.args[0])
		require.LessOrEqual(t, len(buckets), len(want), "a single query bundled %d day buckets", len(buckets))
		got = append(got, buckets...)
	}
	assert.ElementsMatch(t, want, got)
}

func expectedBuckets(end time.Time, lookback time.Duration) []time.Time {
	start := end.Add(-lookback).Truncate(24 * time.Hour)
	var buckets []time.Time
	for ts := start; ts.Before(end); ts = ts.Add(24 * time.Hour) {
		buckets = append(buckets, ts)
	}
	return buckets
}

func allocatedBytes(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}
