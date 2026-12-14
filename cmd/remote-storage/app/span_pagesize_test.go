// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/binary"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// defaultSpanPageSize is the page size querysvc.DefaultPageSize fills in when a
// span search omits one. cmd/remote-storage cannot import that internal package.
const defaultSpanPageSize = 100

// TestServer_FindSpans_EmptyQueryIsBounded drives the remote-storage server
// the way an unauthenticated client does: insecure gRPC, no bearer token, and
// a FindSpans query with no filter, no time bounds, and no page size. The
// response is one default-sized page, not a copy of every stored span.
func TestServer_FindSpans_EmptyQueryIsBounded(t *testing.T) {
	const stored = 150
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 4}, telemetry.NoopSettings(), tenancy.Options{})
	require.NoError(t, err)
	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	require.NoError(t, writer.WriteTraces(context.Background(), storedSpans(stored)))

	server, err := NewServer(
		context.Background(),
		configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0"}},
		factory,
		factory,
		tenancy.NewManager(&tenancy.Options{}),
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})

	conn, err := grpc.NewClient(server.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})
	client := storage.NewTraceReaderClient(conn)

	tests := []struct {
		name  string
		query *storage.SpanQueryParameters
	}{
		{name: "omitted pagination", query: &storage.SpanQueryParameters{}},
		{
			name: "explicit zero page size",
			query: &storage.SpanQueryParameters{
				Pagination: &storage.Pagination{PageSize: 0},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream, err := client.FindSpans(context.Background(), &storage.FindSpansRequest{Query: tt.query})
			require.NoError(t, err)
			count, token, err := recvSpanPage(stream)
			require.NoError(t, err)
			assert.Equal(t, defaultSpanPageSize, count)
			assert.NotEmpty(t, token)
			assert.Greater(t, stored, count)
		})
	}
}

// TestServer_FindSpans_PageSizeAboveMaxIsClamped sends a page size the query
// service would clamp and checks the server returns at most that maximum.
func TestServer_FindSpans_PageSizeAboveMaxIsClamped(t *testing.T) {
	stored := int(tracestore.MaxPageSize) + 1
	factory, err := memory.NewFactory(memory.Configuration{MaxTraces: 4}, telemetry.NoopSettings(), tenancy.Options{})
	require.NoError(t, err)
	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	require.NoError(t, writer.WriteTraces(context.Background(), storedSpans(stored)))

	server, err := NewServer(
		context.Background(),
		configgrpc.ServerConfig{NetAddr: confignet.AddrConfig{Endpoint: ":0"}},
		factory,
		factory,
		tenancy.NewManager(&tenancy.Options{}),
		telemetry.NoopSettings(),
	)
	require.NoError(t, err)
	require.NoError(t, server.Start(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})

	conn, err := grpc.NewClient(server.GRPCAddr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
	})
	client := storage.NewTraceReaderClient(conn)

	stream, err := client.FindSpans(context.Background(), &storage.FindSpansRequest{
		Query: &storage.SpanQueryParameters{
			Pagination: &storage.Pagination{PageSize: tracestore.MaxPageSize + 1},
		},
	})
	require.NoError(t, err)
	count, token, err := recvSpanPage(stream)
	require.NoError(t, err)
	assert.Equal(t, int(tracestore.MaxPageSize), count)
	assert.NotEmpty(t, token)
}

func recvSpanPage(stream storage.TraceReader_FindSpansClient) (int, string, error) {
	var count int
	var token string
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return count, token, nil
		}
		if err != nil {
			return count, token, err
		}
		count += responseSpanCount(resp)
		if resp.GetNextPageToken() != "" {
			token = resp.GetNextPageToken()
		}
	}
}

func responseSpanCount(resp *storage.FindSpansResponse) int {
	spans := resp.GetSpans()
	if spans == nil {
		return 0
	}
	td := spans.ToTraces()
	n := 0
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			n += ss.Spans().Len()
		}
	}
	return n
}

func storedSpans(n int) ptrace.Traces {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range n {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(pcommon.TraceID{1})
		var sid pcommon.SpanID
		binary.BigEndian.PutUint64(sid[:], uint64(i+1))
		span.SetSpanID(sid)
		span.SetName("op")
		ts := base.Add(time.Duration(i) * time.Microsecond)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(ts))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Microsecond)))
	}
	return traces
}
