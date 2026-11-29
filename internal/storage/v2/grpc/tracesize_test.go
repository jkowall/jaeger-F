// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"iter"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

func TestWithOutgoingMaxTraceSize(t *testing.T) {
	ctx := withOutgoingMaxTraceSize(context.Background())
	_, ok := metadata.FromOutgoingContext(ctx)
	assert.False(t, ok)

	ctx = withOutgoingMaxTraceSize(tracestore.WithMaxTraceSize(context.Background(), 7))
	md, ok := metadata.FromOutgoingContext(ctx)
	require.True(t, ok)
	assert.Equal(t, []string{"7"}, md.Get(maxTraceSizeHeader))
}

func TestWithIncomingMaxTraceSize(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   int
	}{
		{name: "absent", want: 0},
		{name: "one", values: []string{"7"}, want: 7},
		{name: "smallest wins", values: []string{"9", "3", "5"}, want: 3},
		{name: "invalid ignored", values: []string{"x", "-1", "0", "4"}, want: 4},
		{name: "all invalid", values: []string{"x", "0"}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := metadata.MD{}
			for _, v := range tt.values {
				md.Append(maxTraceSizeHeader, v)
			}
			ctx := withIncomingMaxTraceSize(metadata.NewIncomingContext(context.Background(), md))
			assert.Equal(t, tt.want, tracestore.MaxTraceSize(ctx))
		})
	}
	assert.Equal(t, 0, tracestore.MaxTraceSize(withIncomingMaxTraceSize(context.Background())))
}

func TestMaxTraceSizeReachesRemoteReader(t *testing.T) {
	trace := makeTestTrace()
	hasCap := mock.MatchedBy(func(ctx context.Context) bool {
		return tracestore.MaxTraceSize(ctx) == 4
	})
	tracesIter := func() iter.Seq2[[]ptrace.Traces, error] {
		return func(yield func([]ptrace.Traces, error) bool) {
			yield([]ptrace.Traces{trace}, nil)
		}
	}
	reader := new(tracestoremocks.Reader)
	reader.On("GetTraces", hasCap, mock.Anything).Return(tracesIter()).Once()
	reader.On("FindTraces", hasCap, mock.Anything).Return(tracesIter()).Once()

	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	server := grpc.NewServer()
	storage.RegisterTraceReaderServer(server, NewHandler(reader, nil, nil))
	client := NewTraceReader(startServer(t, server, listener))

	ctx := tracestore.WithMaxTraceSize(context.Background(), 4)
	for _, err := range client.GetTraces(ctx, tracestore.GetTraceParams{TraceID: pcommon.TraceID([16]byte{1})}) {
		require.NoError(t, err)
	}
	query := tracestore.TraceQueryParams{
		ServiceName:  "service",
		Attributes:   pcommon.NewMap(),
		StartTimeMin: time.Now().Add(-time.Hour),
		StartTimeMax: time.Now(),
	}
	for _, err := range client.FindTraces(ctx, query) {
		require.NoError(t, err)
	}
	reader.AssertExpectations(t)
}
