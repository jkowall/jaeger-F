// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// maxTagPredicates is the most attributes a remote-storage trace search may
// copy into the reader query. FindTraces, FindTraceIDs and FindTraceSummaries
// all go through toTraceQueryParams, which today copies the whole list.
// One attribute past the cap is InvalidArgument and does not call the reader.
const maxTagPredicates = 32

func attributeList(n int) []*storage.KeyValue {
	list := make([]*storage.KeyValue, n)
	for i := 0; i < n; i++ {
		list[i] = &storage.KeyValue{
			Key: fmt.Sprintf("k%04d", i),
			Value: &storage.AnyValue{
				Value: &storage.AnyValue_StringValue{StringValue: "v"},
			},
		}
	}
	return list
}

func traceQuery(n int) *storage.TraceQueryParameters {
	start := time.Unix(1_700_000_000, 0).UTC()
	return &storage.TraceQueryParameters{
		ServiceName:  "frontend",
		Attributes:   attributeList(n),
		StartTimeMin: start,
		StartTimeMax: start.Add(time.Hour),
		SearchDepth:  int32(tracestore.MaxSearchDepth),
	}
}

type remoteCall struct {
	name string
	call func(h *Handler, query *storage.TraceQueryParameters) error
}

func remoteCalls() []remoteCall {
	return []remoteCall{
		{
			name: "FindTraces",
			call: func(h *Handler, query *storage.TraceQueryParameters) error {
				return h.FindTraces(&storage.FindTracesRequest{Query: query}, &testStream{})
			},
		},
		{
			name: "FindTraceIDs",
			call: func(h *Handler, query *storage.TraceQueryParameters) error {
				_, err := h.FindTraceIDs(context.Background(), &storage.FindTraceIDsRequest{Query: query})
				return err
			},
		},
		{
			name: "FindTraceSummaries",
			call: func(h *Handler, query *storage.TraceQueryParameters) error {
				return h.FindTraceSummaries(&storage.FindTraceSummariesRequest{Query: query}, &summaryStream{})
			},
		},
	}
}

func stubReader(reader *tracestoremocks.Reader, calls *int, attrs *int, depth *uint32) {
	note := func(query tracestore.TraceQueryParams) {
		*calls++
		*attrs = query.Attributes.Len()
		*depth = query.SearchDepth
	}
	reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		note(args.Get(1).(tracestore.TraceQueryParams))
	}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()
	reader.On("FindTraceIDs", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		note(args.Get(1).(tracestore.TraceQueryParams))
	}).Return(iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error](func(func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {})).Maybe()
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		note(args.Get(1).(tracestore.TraceQueryParams))
	}).Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {})).Maybe()
}

func TestRemoteStorageAttributesAreCappedBeforeStorage(t *testing.T) {
	for _, method := range remoteCalls() {
		t.Run(method.name, func(t *testing.T) {
			t.Run("a search at the cap reaches the reader once", func(t *testing.T) {
				reader := new(tracestoremocks.Reader)
				var calls, attrs int
				var depth uint32
				stubReader(reader, &calls, &attrs, &depth)
				handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

				err := method.call(handler, traceQuery(maxTagPredicates))
				require.NoError(t, err)
				require.Equal(t, 1, calls)
				require.Equal(t, maxTagPredicates, attrs)
				require.Equal(t, tracestore.MaxSearchDepth, depth)
			})

			t.Run("one attribute over the cap never reaches the reader", func(t *testing.T) {
				reader := new(tracestoremocks.Reader)
				var calls, attrs int
				var depth uint32
				stubReader(reader, &calls, &attrs, &depth)
				handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

				err := method.call(handler, traceQuery(maxTagPredicates+1))
				require.Zero(t, calls)
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				reader.AssertNotCalled(t, method.name, mock.Anything, mock.Anything)
			})

			t.Run("thousands of attributes never reach the reader", func(t *testing.T) {
				reader := new(tracestoremocks.Reader)
				var calls, attrs int
				var depth uint32
				stubReader(reader, &calls, &attrs, &depth)
				handler := NewHandler(reader, new(tracestoremocks.Writer), new(depstoremocks.Reader))

				err := method.call(handler, traceQuery(2000))
				require.Zero(t, calls)
				require.Equal(t, codes.InvalidArgument, status.Code(err))
			})
		})
	}
}
