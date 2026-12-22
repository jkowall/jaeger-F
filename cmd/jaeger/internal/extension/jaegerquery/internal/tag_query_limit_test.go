// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"io"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// maxTagPredicates is the most tags a v1 query gRPC search may copy into the
// storage query. The handler copies query.Tags with no count of its own, so
// the cap is enforced on the query that reaches storage. One extra tag is
// InvalidArgument and does not call the reader.
const maxTagPredicates = 32

func tagMap(n int) map[string]string {
	tags := make(map[string]string, n)
	for i := 0; i < n; i++ {
		tags[fmt.Sprintf("k%04d", i)] = "v"
	}
	return tags
}

func findTracesOverGRPC(t *testing.T, client *grpcClient, n int) error {
	t.Helper()
	start := time.Unix(1_700_000_000, 0).UTC()
	stream, err := client.FindTraces(context.Background(), &api_v2.FindTracesRequest{
		Query: &api_v2.TraceQueryParameters{
			ServiceName:  "frontend",
			Tags:         tagMap(n),
			StartTimeMin: start,
			StartTimeMax: start.Add(time.Hour),
			SearchDepth:  int32(tracestore.MaxSearchDepth),
		},
	})
	require.NoError(t, err)
	_, err = stream.Recv()
	return err
}

func TestV1GRPCTagsAreCappedBeforeStorage(t *testing.T) {
	t.Run("a search at the cap reaches storage once", func(t *testing.T) {
		withServerAndClient(t, func(server *grpcServer, client *grpcClient) {
			var calls, attrs int
			var depth uint32
			server.traceReader.On("FindTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				query := args.Get(1).(tracestore.TraceQueryParams)
				calls++
				attrs = query.Attributes.Len()
				depth = query.SearchDepth
			}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Once()

			err := findTracesOverGRPC(t, client, maxTagPredicates)
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, 1, calls)
			require.Equal(t, maxTagPredicates, attrs)
			require.Equal(t, tracestore.MaxSearchDepth, depth)
		})
	})

	t.Run("one tag over the cap never reaches storage", func(t *testing.T) {
		withServerAndClient(t, func(server *grpcServer, client *grpcClient) {
			var calls int
			server.traceReader.On("FindTraces", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
				calls++
			}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()

			err := findTracesOverGRPC(t, client, maxTagPredicates+1)
			require.Zero(t, calls)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			server.traceReader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
		})
	})

	t.Run("thousands of tags never reach storage", func(t *testing.T) {
		withServerAndClient(t, func(server *grpcServer, client *grpcClient) {
			var calls int
			server.traceReader.On("FindTraces", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
				calls++
			}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()

			err := findTracesOverGRPC(t, client, 2000)
			require.Zero(t, calls)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			server.traceReader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
		})
	})
}
