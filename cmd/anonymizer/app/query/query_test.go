// Copyright (c) 2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

var mockTraceID = pcommon.TraceID([16]byte{15: 0x40})

const mockTraceIDStr = "00000000000000000000000000000040"

// chunk builds one streamed chunk holding a span per name, under a single resource and scope.
func chunk(names ...string) ptrace.Traces {
	traces := ptrace.NewTraces()
	spans := traces.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans()
	for _, name := range names {
		span := spans.AppendEmpty()
		span.SetTraceID(mockTraceID)
		span.SetName(name)
	}
	return traces
}

// testGRPCHandler is a minimal implementation of api_v3.QueryServiceServer
type testGRPCHandler struct {
	api_v3.UnimplementedQueryServiceServer

	chunks  []ptrace.Traces
	err     error
	request *api_v3.GetTraceRequest
}

func (g *testGRPCHandler) GetTrace(r *api_v3.GetTraceRequest, stream api_v3.QueryService_GetTraceServer) error {
	g.request = r
	for _, c := range g.chunks {
		data := jptrace.TracesData(c)
		if err := stream.Send(&data); err != nil {
			return err
		}
	}
	return g.err
}

type testServer struct {
	address net.Addr
	handler *testGRPCHandler
}

func newTestServer(t *testing.T) *testServer {
	h := &testGRPCHandler{}

	server := grpc.NewServer()
	api_v3.RegisterQueryServiceServer(server, h)

	lis, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	var started, exited sync.WaitGroup
	started.Add(1)
	exited.Go(func() {
		started.Done()
		assert.NoError(t, server.Serve(lis))
	})
	started.Wait()
	t.Cleanup(func() {
		server.Stop()
		exited.Wait() // don't allow test to finish before server exits
	})

	return &testServer{
		address: lis.Addr(),
		handler: h,
	}
}

func newQuery(t *testing.T, s *testServer) *Query {
	q, err := New(s.address.String())
	require.NoError(t, err)
	t.Cleanup(func() { q.Close() })
	return q
}

func spanNames(traces ptrace.Traces) []string {
	var names []string
	for _, rs := range traces.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			for _, span := range ss.Spans().All() {
				names = append(names, span.Name())
			}
		}
	}
	return names
}

func TestNew(t *testing.T) {
	server := newTestServer(t)

	query, err := New(server.address.String())
	require.NoError(t, err)
	defer query.Close()

	assert.NotNil(t, query)

	t.Run("invalid address", func(t *testing.T) {
		// Try a definitively invalid URI to trigger parser error in NewClient.
		q, err := New("invalid-scheme://%%")
		if err != nil {
			assert.Nil(t, q)
		} else if q != nil {
			q.Close()
		}
	})
}

func TestClose(t *testing.T) {
	s := newTestServer(t)
	q, err := New(s.address.String())
	require.NoError(t, err)
	assert.NoError(t, q.Close())
}

func TestQueryTrace(t *testing.T) {
	startTime := time.Date(1970, time.January, 1, 0, 0, 0, 1000, time.UTC)
	endTime := time.Date(1970, time.January, 1, 0, 0, 0, 2000, time.UTC)

	t.Run("chunks are merged into one trace", func(t *testing.T) {
		s := newTestServer(t)
		s.handler.chunks = []ptrace.Traces{chunk("a", "b"), chunk("c")}

		traces, err := newQuery(t, s).QueryTrace(mockTraceID, startTime, endTime, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c"}, spanNames(traces))
		assert.Equal(t, 2, traces.ResourceSpans().Len())

		assert.Equal(t, mockTraceIDStr, s.handler.request.GetTraceId())
		assert.Equal(t, startTime, s.handler.request.GetStartTime())
		assert.Equal(t, endTime, s.handler.request.GetEndTime())
	})

	t.Run("chunk larger than the default gRPC receive limit", func(t *testing.T) {
		s := newTestServer(t)
		largeChunk := chunk("a")
		largeChunk.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().PutStr("payload", strings.Repeat("x", 5*1024*1024))
		s.handler.chunks = []ptrace.Traces{largeChunk}

		traces, err := newQuery(t, s).QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, spanNames(traces))
	})

	t.Run("trace larger than the size limit", func(t *testing.T) {
		s := newTestServer(t)
		payloadChunk := chunk("a")
		payloadChunk.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().PutStr("payload", strings.Repeat("x", 600))
		s.handler.chunks = []ptrace.Traces{payloadChunk, payloadChunk, payloadChunk}

		q := newQuery(t, s)
		q.maxTraceBytes = 1500
		_, err := q.QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
		require.ErrorIs(t, err, ErrTraceTooLarge)
	})

	t.Run("chunk larger than the size limit", func(t *testing.T) {
		s := newTestServer(t)
		largeChunk := chunk("a")
		largeChunk.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0).
			Attributes().PutStr("payload", strings.Repeat("x", 2000))
		s.handler.chunks = []ptrace.Traces{largeChunk}

		q := newQuery(t, s)
		q.maxTraceBytes = 1500
		_, err := q.QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
	})

	t.Run("trace not found", func(t *testing.T) {
		s := newTestServer(t)
		s.handler.err = status.Error(codes.NotFound, "trace not found")

		_, err := newQuery(t, s).QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
		require.ErrorIs(t, err, spanstore.ErrTraceNotFound)
	})

	t.Run("other errors pass through", func(t *testing.T) {
		s := newTestServer(t)
		s.handler.chunks = []ptrace.Traces{chunk("a")}
		s.handler.err = status.Error(codes.Internal, "storage is down")

		_, err := newQuery(t, s).QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
		require.ErrorContains(t, err, "storage is down")
		require.NotErrorIs(t, err, spanstore.ErrTraceNotFound)
	})
}

type failingQueryClient struct {
	api_v3.QueryServiceClient
}

func (failingQueryClient) GetTrace(context.Context, *api_v3.GetTraceRequest, ...grpc.CallOption) (api_v3.QueryService_GetTraceClient, error) {
	return nil, status.Error(codes.NotFound, "trace not found")
}

func TestQueryTraceStartError(t *testing.T) {
	q := &Query{client: failingQueryClient{}}
	_, err := q.QueryTrace(mockTraceID, time.Time{}, time.Time{}, 0)
	require.ErrorIs(t, err, spanstore.ErrTraceNotFound)
}

// chunkStream is a GetTrace stream that serves its chunks one per Recv and counts the reads.
type chunkStream struct {
	grpc.ClientStream

	chunks []ptrace.Traces
	reads  int
}

func (s *chunkStream) Recv() (*jptrace.TracesData, error) {
	if s.reads == len(s.chunks) {
		return nil, io.EOF
	}
	data := jptrace.TracesData(s.chunks[s.reads])
	s.reads++
	return &data, nil
}

type chunkQueryClient struct {
	api_v3.QueryServiceClient

	stream *chunkStream
	ctx    context.Context
}

func (c *chunkQueryClient) GetTrace(ctx context.Context, _ *api_v3.GetTraceRequest, _ ...grpc.CallOption) (api_v3.QueryService_GetTraceClient, error) {
	c.ctx = ctx
	return c.stream, nil
}

func TestQueryTraceMaxSpans(t *testing.T) {
	tests := []struct {
		name      string
		maxSpans  int
		wantReads int
		wantSpans []string
	}{
		{name: "stops reading at the limit", maxSpans: 2, wantReads: 1, wantSpans: []string{"a", "b"}},
		{name: "keeps the chunk that crosses the limit", maxSpans: 3, wantReads: 2, wantSpans: []string{"a", "b", "c", "d"}},
		{name: "reads the whole trace below the limit", maxSpans: 10, wantReads: 3, wantSpans: []string{"a", "b", "c", "d", "e"}},
		{name: "no limit", maxSpans: 0, wantReads: 3, wantSpans: []string{"a", "b", "c", "d", "e"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &chunkQueryClient{
				stream: &chunkStream{chunks: []ptrace.Traces{chunk("a", "b"), chunk("c", "d"), chunk("e")}},
			}
			q := &Query{client: client, maxTraceBytes: MaxTraceBytes}

			traces, err := q.QueryTrace(mockTraceID, time.Time{}, time.Time{}, tt.maxSpans)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSpans, spanNames(traces))
			assert.Equal(t, tt.wantReads, client.stream.reads)
			require.ErrorIs(t, client.ctx.Err(), context.Canceled, "the stream must be canceled on return")
		})
	}
}

func TestUnwrapNotFoundErr(t *testing.T) {
	require.ErrorIs(t, unwrapNotFoundErr(status.Error(codes.NotFound, "x")), spanstore.ErrTraceNotFound)
	other := errors.New("other")
	assert.Equal(t, other, unwrapNotFoundErr(other))
}
