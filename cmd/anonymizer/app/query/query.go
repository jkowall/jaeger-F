// Copyright (c) 2020 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

// MaxTraceBytes is the most encoded trace data QueryTrace accepts for one trace,
// whether it arrives as one message or as many.
const MaxTraceBytes = 128 << 20

// ErrTraceTooLarge is returned when a trace is larger than MaxTraceBytes.
var ErrTraceTooLarge = errors.New("trace is too large to download")

// Query represents a jaeger-query's query for trace-id
type Query struct {
	client        api_v3.QueryServiceClient
	conn          *grpc.ClientConn
	maxTraceBytes int
}

// New creates a Query object
func New(addr string) (*Query, error) {
	conn, err := grpc.NewClient(
		addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect with the jaeger-query service: %w", err)
	}

	return &Query{
		client:        api_v3.NewQueryServiceClient(conn),
		conn:          conn,
		maxTraceBytes: MaxTraceBytes,
	}, nil
}

// unwrapNotFoundErr is a conversion function
func unwrapNotFoundErr(err error) error {
	if status.Code(err) == codes.NotFound {
		return spanstore.ErrTraceNotFound
	}
	return err
}

// QueryTrace queries for a trace and returns it, with the chunks of the stream merged into one.
// When maxSpans is positive, it stops reading the stream once it holds at least maxSpans spans,
// so the result can hold more spans than that, from the last chunk read. It fails with
// ErrTraceTooLarge instead of holding more than MaxTraceBytes of trace data.
func (q *Query) QueryTrace(traceID pcommon.TraceID, startTime time.Time, endTime time.Time, maxSpans int) (ptrace.Traces, error) {
	request := api_v3.GetTraceRequest{
		TraceId:   traceID.String(),
		StartTime: startTime,
		EndTime:   endTime,
	}

	// Canceling the stream when returning early tells the server to stop sending.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A whole trace can arrive as one message, and a gRPC client rejects
	// a message above 4 MiB by default.
	stream, err := q.client.GetTrace(ctx, &request, grpc.MaxCallRecvMsgSize(q.maxTraceBytes))
	if err != nil {
		return ptrace.Traces{}, unwrapNotFoundErr(err)
	}

	trace := ptrace.NewTraces()
	spanCount, size := 0, 0
	for maxSpans <= 0 || spanCount < maxSpans {
		received, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ptrace.Traces{}, unwrapNotFoundErr(err)
		}
		size += received.Size()
		if size > q.maxTraceBytes {
			return ptrace.Traces{}, fmt.Errorf(
				"%w: it exceeds %d bytes, lower --max-spans-count to export part of it",
				ErrTraceTooLarge, q.maxTraceBytes)
		}
		chunk := received.ToTraces()
		spanCount += chunk.SpanCount()
		chunk.ResourceSpans().MoveAndAppendTo(trace.ResourceSpans())
	}

	return trace, nil
}

// Close closes the grpc client connection
func (q *Query) Close() error {
	return q.conn.Close()
}
