// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// GetTraces must refuse a query list longer than tracestore.MaxSearchDepth before it
// asks the reader for anything, and it must hand the reader each distinct trace id once.
// MaxSearchDepth is the largest search window the storage API already accepts, so a full
// page of distinct ids still fits and a repeated id does not multiply the read.

func repeatedQueries(id []byte, n int, start, end time.Time) []*storage.GetTraceParams {
	query := make([]*storage.GetTraceParams, n)
	for i := range query {
		query[i] = &storage.GetTraceParams{TraceId: append([]byte(nil), id...), StartTime: start, EndTime: end}
	}
	return query
}

func TestHandler_GetTraces_RejectsOversizedIDListBeforeRead(t *testing.T) {
	reader := &recordingTraceReader{}
	handler := NewHandler(reader, nil, nil)
	stream := &testStream{}
	id := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	err := handler.GetTraces(&storage.GetTracesRequest{
		Query: repeatedQueries(id, int(tracestore.MaxSearchDepth)+1, time.Time{}, time.Time{}),
	}, stream)

	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, reader.calls, "an oversized id list must not reach the reader")
	require.Empty(t, stream.sent, "no trace is sent before the request is refused")
}

func TestHandler_GetTraces_LoadsEachDistinctIDOnce(t *testing.T) {
	start := time.Unix(10, 0).UTC()
	end := start.Add(time.Minute)
	id := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	other := []byte{9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9}

	reader := &recordingTraceReader{}
	handler := NewHandler(reader, nil, nil)
	stream := &testStream{}

	// A list at the cap: many copies of one id, then a second id with a different window.
	query := repeatedQueries(id, int(tracestore.MaxSearchDepth)-1, start, end)
	query = append(query, &storage.GetTraceParams{
		TraceId:   other,
		StartTime: start.Add(time.Second),
		EndTime:   end.Add(time.Second),
	})
	err := handler.GetTraces(&storage.GetTracesRequest{Query: query}, stream)
	require.NoError(t, err)
	require.Equal(t, 1, reader.calls)
	require.Len(t, reader.params, 2)
	require.Equal(t, traceIDFromBytes(id), reader.params[0].TraceID)
	require.Equal(t, start, reader.params[0].Start)
	require.Equal(t, end, reader.params[0].End)
	require.Equal(t, traceIDFromBytes(other), reader.params[1].TraceID)
}

func TestHandler_GetTraces_DuplicateIDsAtTheCapAreOneRead(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	end := time.Unix(2, 0).UTC()
	id := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	reader := &recordingTraceReader{}
	handler := NewHandler(reader, nil, nil)
	stream := &testStream{}

	err := handler.GetTraces(&storage.GetTracesRequest{
		Query: repeatedQueries(id, int(tracestore.MaxSearchDepth), start, end),
	}, stream)
	require.NoError(t, err)
	require.Equal(t, 1, reader.calls)
	require.Len(t, reader.params, 1)
	require.Equal(t, traceIDFromBytes(id), reader.params[0].TraceID)
	require.True(t, reader.params[0].Start.Equal(start))
	require.True(t, reader.params[0].End.Equal(end))
}

// recordingTraceReader records the id list GetTraces receives. Other Reader methods
// come from the embedded mock and panic if Handler.GetTraces calls them.
type recordingTraceReader struct {
	*tracestoremocks.Reader
	params []tracestore.GetTraceParams
	calls  int
}

func (r *recordingTraceReader) GetTraces(_ context.Context, ids ...tracestore.GetTraceParams) iter.Seq2[[]ptrace.Traces, error] {
	r.calls++
	r.params = append([]tracestore.GetTraceParams(nil), ids...)
	trace := makeTestTrace()
	return func(yield func([]ptrace.Traces, error) bool) {
		yield([]ptrace.Traces{trace}, nil)
	}
}
