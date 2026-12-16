// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/binary"
	"io"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// The v1 gRPC handlers collect QueryService output and then assemble it again
// with an unlimited aggregator before the first chunk is sent. These tests fail
// until a capped read, raw or aggregated, stops the storage iterator and the
// spans written to the stream stay within that cap.

const (
	grpcAssemblyCap   = 4
	grpcAssemblySpans = 20
)

func TestBoundedTraceAssemblyGRPCV2GetTrace(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(grpcRawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				spans, reads := grpcV2GetTrace(t, raw, 3)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				spans, reads := grpcV2GetTrace(t, raw, grpcAssemblySpans)
				require.Positive(t, reads)
				require.LessOrEqual(t, reads, grpcAssemblyCap+1)
				require.Less(t, reads, grpcAssemblySpans)
				require.Positive(t, spans)
				require.LessOrEqual(t, spans, grpcAssemblyCap)
			})
		})
	}
}

func TestBoundedTraceAssemblyGRPCV2FindTraces(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(grpcRawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				spans, reads := grpcV2FindTraces(t, raw, 3)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				spans, reads := grpcV2FindTraces(t, raw, grpcAssemblySpans)
				require.Positive(t, reads)
				require.LessOrEqual(t, reads, grpcAssemblyCap+1)
				require.Less(t, reads, grpcAssemblySpans)
				require.Positive(t, spans)
				require.LessOrEqual(t, spans, grpcAssemblyCap)
			})
		})
	}
}

func grpcV2GetTrace(t *testing.T, raw bool, n int) (int, int) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(grpcChunkSeq(&reads, grpcAssemblyTraceID, n)).Once()
	client := grpcV2Client(t, reader)
	stream, err := client.GetTrace(context.Background(), &api_v2.GetTraceRequest{
		TraceID:   grpcV1TraceID,
		RawTraces: raw,
	})
	require.NoError(t, err)
	return recvSpans(t, stream), reads
}

func grpcV2FindTraces(t *testing.T, raw bool, n int) (int, int) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("FindTraces", mock.Anything, mock.AnythingOfType("tracestore.TraceQueryParams")).
		Return(grpcChunkSeq(&reads, grpcAssemblyTraceID, n)).Once()
	client := grpcV2Client(t, reader)
	stream, err := client.FindTraces(context.Background(), &api_v2.FindTracesRequest{
		Query: &api_v2.TraceQueryParameters{
			ServiceName:  "frontend",
			StartTimeMin: grpcWindowMin,
			StartTimeMax: grpcWindowMax,
			RawTraces:    raw,
		},
	})
	require.NoError(t, err)
	return recvSpans(t, stream), reads
}

type spanReceiver interface {
	Recv() (*api_v2.SpansResponseChunk, error)
}

func recvSpans(t *testing.T, stream spanReceiver) int {
	t.Helper()
	n := 0
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			return n
		}
		require.NoError(t, err)
		n += len(chunk.Spans)
	}
}

func grpcV2Client(t *testing.T, reader tracestore.Reader) *grpcClient {
	t.Helper()
	qs := querysvc.NewQueryService(reader, &depstoremocks.Reader{}, querysvc.QueryServiceOptions{
		MaxTraceSize: grpcAssemblyCap,
	})
	server, addr := newGRPCServer(t, qs, zap.NewNop(), &tenancy.Manager{})
	t.Cleanup(server.Stop)
	client := newGRPCClient(t, addr.String())
	t.Cleanup(func() { _ = client.conn.Close() })
	return client
}

func grpcChunkSeq(reads *int, traceID pcommon.TraceID, n int) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		for i := 0; i < n; i++ {
			*reads++
			td := ptrace.NewTraces()
			rs := td.ResourceSpans().AppendEmpty()
			rs.Resource().Attributes().PutStr("service.name", "frontend")
			span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
			span.SetTraceID(traceID)
			var sid [8]byte
			binary.BigEndian.PutUint64(sid[:], uint64(i+1))
			span.SetSpanID(sid)
			span.SetName("op")
			span.SetStartTimestamp(grpcAssemblyStart)
			span.SetEndTimestamp(grpcAssemblyStart + pcommon.Timestamp(time.Millisecond))
			if !yield([]ptrace.Traces{td}, nil) {
				return
			}
		}
	}
}

func grpcRawName(raw bool) string {
	if raw {
		return "raw traces"
	}
	return "aggregated"
}

var (
	grpcAssemblyTraceID = pcommon.TraceID{15: 1}
	grpcV1TraceID       = model.TraceID{Low: 1}
	grpcWindowMin       = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	grpcWindowMax       = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	grpcAssemblyStart   = pcommon.NewTimestampFromTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
)
