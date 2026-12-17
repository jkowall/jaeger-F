// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	samplingmodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	v1badger "github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	v2badger "github.com/jaegertracing/jaeger/internal/storage/v2/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// TestQuerySearchWithExpiredSpansAndSamplingKeys is the query HTTP and gRPC
// search that reads a Badger database holding expired span keys and an
// unexpired adaptive-sampling key. Both searches must finish and report that
// no traces are left. The query servers recover a panic into an error for
// that call, and the next search hits the same panic.
func TestQuerySearchWithExpiredSpansAndSamplingKeys(t *testing.T) {
	cfg := v1badger.DefaultConfig()
	cfg.Ephemeral = true
	cfg.TTL.Spans = -time.Second

	factory, err := v2badger.NewFactory(*cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.Close())
	})

	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	samplingStore, err := factory.CreateSamplingStore(1)
	require.NoError(t, err)
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	dependencyReader, err := factory.CreateDependencyReader()
	require.NoError(t, err)

	require.NoError(t, v1adapter.GetV1Writer(writer).WriteSpan(context.Background(), &model.Span{
		TraceID:       model.TraceID{High: 1, Low: 2},
		SpanID:        7,
		OperationName: searchOperationName,
		StartTime:     time.Now().Add(-time.Minute),
		Duration:      5 * time.Millisecond,
		Process:       &model.Process{ServiceName: searchServiceName},
		Tags: model.KeyValues{{
			Key:   searchAttributeKey,
			VType: model.StringType,
			VStr:  searchAttributeValue,
		}},
	}))
	require.NoError(t, samplingStore.InsertThroughput([]*samplingmodel.Throughput{{
		Service:       searchServiceName,
		Operation:     searchOperationName,
		Count:         1,
		Probabilities: map[string]struct{}{"0.1": {}},
	}}))
	require.NoError(t, samplingStore.InsertProbabilitiesAndQPS(
		"collector",
		samplingmodel.ServiceOperationProbabilities{searchServiceName: {searchOperationName: 0.2}},
		samplingmodel.ServiceOperationQPS{searchServiceName: {searchOperationName: 1}},
	))

	queryService := querysvc.NewQueryService(reader, dependencyReader, querysvc.QueryServiceOptions{})
	gateway := &HTTPGateway{QueryService: queryService, Logger: zap.NewNop()}
	mux := http.NewServeMux()
	gateway.RegisterRoutes(mux)
	grpcHandler := &Handler{QueryService: queryService}

	for range 2 {
		assertQueryHTTPFindsNothing(t, mux)
		assertQueryGRPCFindsNothing(t, grpcHandler)
	}
}

const (
	searchServiceName    = "payments"
	searchOperationName  = "charge"
	searchAttributeKey   = "http.status_code"
	searchAttributeValue = "200"
)

func assertQueryHTTPFindsNothing(t *testing.T, handler http.Handler) {
	t.Helper()
	start := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	end := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	queries := []url.Values{
		{
			"query.serviceName":  {searchServiceName},
			"query.startTimeMin": {start},
			"query.startTimeMax": {end},
		},
		{
			"query.serviceName":   {searchServiceName},
			"query.operationName": {searchOperationName},
			"query.startTimeMin":  {start},
			"query.startTimeMax":  {end},
		},
		{
			"query.serviceName":  {searchServiceName},
			"query.attributes":   {`{"` + searchAttributeKey + `":"` + searchAttributeValue + `"}`},
			"query.startTimeMin": {start},
			"query.startTimeMax": {end},
		},
		{
			"query.serviceName":  {searchServiceName},
			"query.startTimeMin": {start},
			"query.startTimeMax": {end},
			"query.durationMin":  {"1ms"},
			"query.durationMax":  {"1s"},
		},
	}
	for _, query := range queries {
		req := httptest.NewRequest(http.MethodGet, "/api/v3/traces?"+query.Encode(), nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code)
	}
}

func assertQueryGRPCFindsNothing(t *testing.T, handler *Handler) {
	t.Helper()
	err := handler.internalFindTraces(context.Background(), &api_v3.FindTracesRequest{
		Query: &api_v3.TraceQueryParameters{
			ServiceName:   searchServiceName,
			OperationName: searchOperationName,
			Attributes:    map[string]string{searchAttributeKey: searchAttributeValue},
			StartTimeMin:  time.Now().Add(-time.Hour),
			StartTimeMax:  time.Now().Add(time.Hour),
			DurationMin:   time.Millisecond,
			DurationMax:   time.Second,
		},
	}, func(*jptrace.TracesData) error { return nil })
	require.NoError(t, err)
}
