// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	casdep "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/dependencystore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// maxDependencyWindow matches the limit enforced by the Cassandra dependency
// reader tests: a dependency read may span at most 30 days. Every query-service
// entry point funnels through QueryService.GetDependencies and then the v2
// reader adapter, which turns the two timestamps back into a lookback. These
// tests pass that lookback through to a real v2 Cassandra DependencyStore.
const maxDependencyWindow = 30 * 24 * time.Hour

var dependencyWindowEnd = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

func TestDependencyEndpointsRejectOversizedWindowsBeforeCassandraQuery(t *testing.T) {
	// Largest lookback parsePositiveDuration accepts: milliseconds, checked
	// against MaxInt64/time.Millisecond so the product does not overflow.
	maxLookbackParam := strconv.FormatInt(int64(math.MaxInt64/int64(time.Millisecond)), 10)
	justOverParam := strconv.FormatInt(int64((maxDependencyWindow+time.Millisecond)/time.Millisecond), 10)

	end := dependencyWindowEnd
	centuryStart := end.Add(time.Duration(math.MinInt64))

	testCases := []struct {
		name string
		call func(t *testing.T, h dependencyHarness)
	}{
		{
			name: "http largest lookback",
			call: func(t *testing.T, h dependencyHarness) {
				status, body := h.get(t, "/api/dependencies?endTs="+millis(end)+"&lookback="+maxLookbackParam)
				require.GreaterOrEqualf(t, status, http.StatusBadRequest, "body: %s bucketCounts: %v", body, bucketCounts(h.queries))
			},
		},
		{
			name: "http one millisecond over 30 days",
			call: func(t *testing.T, h dependencyHarness) {
				status, body := h.get(t, "/api/dependencies?endTs="+millis(end)+"&lookback="+justOverParam)
				require.GreaterOrEqualf(t, status, http.StatusBadRequest, "body: %s bucketCounts: %v", body, bucketCounts(h.queries))
			},
		},
		{
			name: "grpc v2 largest window and no credential",
			call: func(t *testing.T, h dependencyHarness) {
				_, err := h.grpc.GetDependencies(t.Context(), &api_v2.GetDependenciesRequest{
					StartTime: centuryStart,
					EndTime:   end,
				})
				require.Errorf(t, err, "bucketCounts: %v", bucketCounts(h.queries))
			},
		},
		{
			name: "grpc v2 one nanosecond over 30 days",
			call: func(t *testing.T, h dependencyHarness) {
				_, err := h.grpc.GetDependencies(t.Context(), &api_v2.GetDependenciesRequest{
					StartTime: end.Add(-(maxDependencyWindow + time.Nanosecond)),
					EndTime:   end,
				})
				require.Errorf(t, err, "bucketCounts: %v", bucketCounts(h.queries))
			},
		},
		{
			name: "grpc v3 largest window and no credential",
			call: func(t *testing.T, h dependencyHarness) {
				_, err := h.grpcV3.GetDependencies(t.Context(), &api_v3.GetDependenciesRequest{
					StartTime: centuryStart,
					EndTime:   end,
				})
				require.Errorf(t, err, "bucketCounts: %v", bucketCounts(h.queries))
			},
		},
		{
			name: "grpc v3 one nanosecond over 30 days",
			call: func(t *testing.T, h dependencyHarness) {
				_, err := h.grpcV3.GetDependencies(t.Context(), &api_v3.GetDependenciesRequest{
					StartTime: end.Add(-(maxDependencyWindow + time.Nanosecond)),
					EndTime:   end,
				})
				require.Errorf(t, err, "bucketCounts: %v", bucketCounts(h.queries))
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDependencyHarness(t)
			tc.call(t, h)
			require.Empty(t, bucketCounts(h.queries))
		})
	}
}

func TestDependencyEndpointsAllow30DayWindow(t *testing.T) {
	h := newDependencyHarness(t)
	end := dependencyWindowEnd
	lookbackParam := strconv.FormatInt(int64(maxDependencyWindow/time.Millisecond), 10)

	status, body := h.get(t, "/api/dependencies?endTs="+millis(end)+"&lookback="+lookbackParam)
	require.Equalf(t, http.StatusOK, status, "body: %s", body)

	_, err := h.grpc.GetDependencies(t.Context(), &api_v2.GetDependenciesRequest{
		StartTime: end.Add(-maxDependencyWindow),
		EndTime:   end,
	})
	require.NoError(t, err)

	_, err = h.grpcV3.GetDependencies(t.Context(), &api_v3.GetDependenciesRequest{
		StartTime: end.Add(-maxDependencyWindow),
		EndTime:   end,
	})
	require.NoError(t, err)

	require.NotEmpty(t, *h.queries)
	for _, q := range *h.queries {
		buckets, ok := q.args[0].([]time.Time)
		require.True(t, ok)
		assert.LessOrEqual(t, len(buckets), 31, "one IN list held more than the days in a 30-day window")
	}
}

type recordedQuery struct {
	stmt string
	args []any
}

type dependencyHarness struct {
	queries *[]recordedQuery
	grpc    *GRPCHandler
	grpcV3  *apiv3.Handler
	http    *httptest.Server
}

func (h dependencyHarness) get(t *testing.T, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.http.URL+path, http.NoBody)
	require.NoError(t, err)
	res, err := h.http.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(body)
}

func newDependencyHarness(t *testing.T) dependencyHarness {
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

	store, err := casdep.NewDependencyStore(session, metrics.NullFactory, zap.NewNop(), casdep.V2)
	require.NoError(t, err)
	qs := querysvc.NewQueryService(nil, v1adapter.NewDependencyReader(store), querysvc.QueryServiceOptions{})

	api := NewAPIHandler(qs, HandlerOptions.Logger(zap.NewNop()))
	mux := http.NewServeMux()
	api.RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return dependencyHarness{
		queries: &queries,
		grpc:    NewGRPCHandler(qs, GRPCHandlerOptions{Logger: zap.NewNop()}),
		grpcV3:  &apiv3.Handler{QueryService: qs},
		http:    server,
	}
}

func bucketCounts(queries *[]recordedQuery) []int {
	if queries == nil {
		return nil
	}
	counts := make([]int, 0, len(*queries))
	for _, q := range *queries {
		buckets, _ := q.args[0].([]time.Time)
		counts = append(counts, len(buckets))
	}
	return counts
}

func millis(t time.Time) string {
	return strconv.FormatInt(t.UnixMilli(), 10)
}
