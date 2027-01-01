// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// The remote-storage server, started the way cmd/remote-storage starts it, accepts a
// GetTraces call that carries no bearer token. A list longer than tracestore.MaxSearchDepth
// is refused before any stored trace is copied back, and repeated ids of one stored trace
// come back once.

func TestRemoteStorage_GetTraces_UnauthenticatedDuplicateIDsAreOneTrace(t *testing.T) {
	client := startMemoryServer(t)
	traceID := exportOneTrace(t, client)

	stream, err := client.GetTraces(context.Background(), &storage.GetTracesRequest{
		Query: repeatedTraceQueries(traceID, 32),
	})
	require.NoError(t, err)
	n, err := recvTraces(stream)
	require.NoError(t, err)
	require.Equal(t, 1, n, "repeating one stored trace id must not copy that trace once per id")
}

func TestRemoteStorage_GetTraces_UnauthenticatedOversizedIDListIsRefused(t *testing.T) {
	client := startMemoryServer(t)
	traceID := exportOneTrace(t, client)

	stream, err := client.GetTraces(context.Background(), &storage.GetTracesRequest{
		Query: repeatedTraceQueries(traceID, int(tracestore.MaxSearchDepth)+1),
	})
	require.NoError(t, err)
	n, err := recvTraces(stream)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, n, "no trace is streamed before the oversized id list is refused")
}

func startMemoryServer(t *testing.T) *grpcClient {
	t.Helper()
	tenancyOptions := tenancy.Options{}
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 10}, telemetry.NoopSettings(), tenancyOptions)
	require.NoError(t, err)

	server, err := NewServer(
		context.Background(),
		configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0"}},
		factory,
		factory,
		tenancy.NewManager(&tenancyOptions),
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})

	client := newGRPCClient(t, server.GRPCAddr(), nil, tenancy.NewManager(&tenancyOptions))
	t.Cleanup(func() {
		require.NoError(t, client.conn.Close())
	})
	return client
}

func exportOneTrace(t *testing.T, client *grpcClient) []byte {
	t.Helper()
	traceID := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	td := ptrace.NewTraces()
	span := td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(pcommon.SpanID{1, 2, 3, 4, 5, 6, 7, 8})
	span.SetName("op")
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Unix(10, 0)))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Unix(11, 0)))

	// No bearer token is attached. The default server must still accept the write,
	// which is what lets a caller store the trace it then repeats.
	_, err := ptraceotlp.NewGRPCClient(client.conn).Export(context.Background(), ptraceotlp.NewExportRequestFromTraces(td))
	require.NoError(t, err)
	return traceID[:]
}

func repeatedTraceQueries(traceID []byte, n int) []*storage.GetTraceParams {
	query := make([]*storage.GetTraceParams, n)
	for i := range query {
		query[i] = &storage.GetTraceParams{TraceId: append([]byte(nil), traceID...)}
	}
	return query
}

func recvTraces(stream storage.TraceReader_GetTracesClient) (int, error) {
	var n int
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		n++
	}
}
