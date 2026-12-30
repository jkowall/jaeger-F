// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	dependencystoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"iter"
)

// v2TraceStream is the server stream FindTraces writes to.
type v2TraceStream struct {
	grpc.ServerStream
}

func (v2TraceStream) Context() context.Context { return context.Background() }

func (v2TraceStream) Send(*api_v2.SpansResponseChunk) error { return nil }

func TestGRPCV2_RejectsUnboundedSearchWindow(t *testing.T) {
	reader := &tracestoremocks.Reader{}
	reader.Test(t)
	reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{
		WithoutServiceName: true,
	}, nil).Maybe()
	reader.On("FindTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()
	handler := NewGRPCHandler(
		querysvc.NewQueryService(reader, &dependencystoremocks.Reader{}, querysvc.QueryServiceOptions{}),
		GRPCHandlerOptions{Logger: zap.NewNop()},
	)

	err := handler.FindTraces(&api_v2.FindTracesRequest{Query: &api_v2.TraceQueryParameters{
		ServiceName:  "frontend",
		StartTimeMin: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
		StartTimeMax: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		DurationMin:  1000 * time.Hour,
	}}, v2TraceStream{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
	assert.Contains(t, status.Convert(err).Message(), "window")
	assert.Empty(t, reader.Calls)
}
