// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package badger_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"google.golang.org/grpc"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore"
	samplingmodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	v1badger "github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	v2badger "github.com/jaegertracing/jaeger/internal/storage/v2/badger"
	grpcstorage "github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const (
	searchService   = "payments"
	searchOperation = "charge"
	searchTagKey    = "http.status_code"
	searchTagValue  = "200"
)

// TestTraceSearchWithExpiredSpansAndSamplingKeys stores traces and adaptive-sampling
// records in one Badger database, the way the v1 and v2 factories wire a shared store.
// Span keys carry the span TTL and drop out of iteration once that TTL has passed.
// Sampling keys are written without an expiry. A trace search must still finish, and
// the same search must finish again: a panic on the first search is what takes the
// query API down and, on the remote-storage server, exits the process.
func TestTraceSearchWithExpiredSpansAndSamplingKeys(t *testing.T) {
	t.Run("throughput", func(t *testing.T) {
		exerciseSamplingKeySearch(t, func(t *testing.T, store samplingstore.Store) {
			err := store.InsertThroughput([]*samplingmodel.Throughput{{
				Service:       searchService,
				Operation:     searchOperation,
				Count:         2,
				Probabilities: map[string]struct{}{"0.1": {}},
			}})
			require.NoError(t, err)
			got, err := store.GetThroughput(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			require.NoError(t, err)
			require.NotEmpty(t, got)
		})
	})
	t.Run("probabilities", func(t *testing.T) {
		exerciseSamplingKeySearch(t, func(t *testing.T, store samplingstore.Store) {
			probabilities := samplingmodel.ServiceOperationProbabilities{
				searchService: {searchOperation: 0.2},
			}
			qps := samplingmodel.ServiceOperationQPS{
				searchService: {searchOperation: 1.5},
			}
			require.NoError(t, store.InsertProbabilitiesAndQPS("collector", probabilities, qps))
			got, err := store.GetLatestProbabilities()
			require.NoError(t, err)
			require.NotEmpty(t, got)
		})
	})
}

func exerciseSamplingKeySearch(t *testing.T, writeSampling func(t *testing.T, store samplingstore.Store)) {
	t.Helper()

	cfg := v1badger.DefaultConfig()
	cfg.Ephemeral = true
	// A negative TTL stamps span and index keys with an expiry already in the past.
	// Badger hides those keys from iterators. Sampling entries do not set an expiry.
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

	traceID := model.TraceID{High: 1, Low: 2}
	span := &model.Span{
		TraceID:       traceID,
		SpanID:        7,
		OperationName: searchOperation,
		StartTime:     time.Now().Add(-time.Minute),
		Duration:      5 * time.Millisecond,
		Process: &model.Process{
			ServiceName: searchService,
		},
		Tags: model.KeyValues{{
			Key:   searchTagKey,
			VType: model.StringType,
			VStr:  searchTagValue,
		}},
	}
	require.NoError(t, v1adapter.GetV1Writer(writer).WriteSpan(context.Background(), span))

	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	spanReader := v1adapter.GetV1Reader(reader)

	_, err = spanReader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: traceID})
	require.ErrorIs(t, err, spanstore.ErrTraceNotFound)

	// The index walk has to succeed while the database holds no sampling keys, so a
	// later failure is the sampling key and not an empty index.
	assertTraceSearchesFinish(t, reader, spanReader)

	writeSampling(t, samplingStore)

	_, err = spanReader.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: traceID})
	require.ErrorIs(t, err, spanstore.ErrTraceNotFound)

	assertTraceSearchesFinish(t, reader, spanReader)
	assertTraceSearchesFinish(t, reader, spanReader)

	// The remote-storage gRPC server registers this handler and does not recover
	// panics, so a panic here is the process exit.
	storageServer := grpcstorage.NewHandler(reader, writer, nil)
	assertRemoteStorageSearchFinishes(t, storageServer)
	assertRemoteStorageSearchFinishes(t, storageServer)
}

func assertTraceSearchesFinish(t *testing.T, reader tracestore.Reader, spanReader spanstore.Reader) {
	t.Helper()
	start := time.Now().Add(-time.Hour)
	end := time.Now().Add(time.Hour)

	queries := []spanstore.TraceQueryParameters{
		{
			ServiceName:  searchService,
			StartTimeMin: start,
			StartTimeMax: end,
		},
		{
			ServiceName:   searchService,
			OperationName: searchOperation,
			StartTimeMin:  start,
			StartTimeMax:  end,
		},
		{
			ServiceName:  searchService,
			Tags:         map[string]string{searchTagKey: searchTagValue},
			StartTimeMin: start,
			StartTimeMax: end,
		},
		{
			ServiceName:  searchService,
			StartTimeMin: start,
			StartTimeMax: end,
			DurationMin:  time.Millisecond,
			DurationMax:  time.Second,
		},
	}
	for _, query := range queries {
		ids, err := spanReader.FindTraceIDs(context.Background(), &query)
		require.NoError(t, err)
		require.Empty(t, ids)

		traces, err := spanReader.FindTraces(context.Background(), &query)
		require.NoError(t, err)
		require.Empty(t, traces)

		attributes := pcommon.NewMap()
		attributes.EnsureCapacity(len(query.Tags))
		for key, value := range query.Tags {
			attributes.PutStr(key, value)
		}
		v2Query := tracestore.TraceQueryParams{
			ServiceName:   query.ServiceName,
			OperationName: query.OperationName,
			Attributes:    attributes,
			StartTimeMin:  query.StartTimeMin,
			StartTimeMax:  query.StartTimeMax,
			DurationMin:   query.DurationMin,
			DurationMax:   query.DurationMax,
			SearchDepth:   query.NumTraces,
		}
		var found int
		for batch, err := range reader.FindTraces(context.Background(), v2Query) {
			require.NoError(t, err)
			found += len(batch)
		}
		require.Zero(t, found)

		for chunk, err := range reader.FindTraceIDs(context.Background(), v2Query) {
			require.NoError(t, err)
			require.Empty(t, chunk.Results)
		}
	}
}

func assertRemoteStorageSearchFinishes(t *testing.T, server *grpcstorage.Handler) {
	t.Helper()
	err := server.FindTraces(&storage.FindTracesRequest{
		Query: &storage.TraceQueryParameters{
			ServiceName:   searchService,
			OperationName: searchOperation,
			StartTimeMin:  time.Now().Add(-time.Hour),
			StartTimeMax:  time.Now().Add(time.Hour),
			Attributes: []*storage.KeyValue{{
				Key: searchTagKey,
				Value: &storage.AnyValue{
					Value: &storage.AnyValue_StringValue{StringValue: searchTagValue},
				},
			}},
			DurationMin: time.Millisecond,
			DurationMax: time.Second,
		},
	}, findTracesServer{})
	require.NoError(t, err)
}

// findTracesServer is the stream the remote-storage handler writes to. The server
// calls Context and Send; nothing else on the stream is used.
type findTracesServer struct {
	grpc.ServerStream
}

func (findTracesServer) Context() context.Context { return context.Background() }

func (findTracesServer) Send(*jptrace.TracesData) error { return nil }
