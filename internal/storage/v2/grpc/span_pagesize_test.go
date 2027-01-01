// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// defaultSpanPageSize is the page size querysvc.DefaultPageSize fills in when a
// span search omits one. This package cannot import that internal query-service
// package, so the value is repeated here.
const defaultSpanPageSize uint32 = 100

// TestHandler_FindSpansBoundsPageSize pins the storage handler's half of a
// remote-storage span search. An omitted or zero page size is the default the
// query service fills in, and a larger size is clamped to tracestore.MaxPageSize,
// before the reader is called. The reader sees the bounded size, not the size
// on the wire.
func TestHandler_FindSpansBoundsPageSize(t *testing.T) {
	start := time.Unix(10, 0).UTC()
	end := time.Unix(20, 0).UTC()
	tests := []struct {
		name     string
		pageSize uint32
		want     uint32
	}{
		{name: "omitted pagination", pageSize: 0, want: defaultSpanPageSize},
		{name: "explicit zero", pageSize: 0, want: defaultSpanPageSize},
		{name: "above maximum", pageSize: tracestore.MaxPageSize + 50, want: tracestore.MaxPageSize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := &storage.SpanQueryParameters{
				StartTimeMin: start,
				StartTimeMax: end,
			}
			if tt.name != "omitted pagination" {
				query.Pagination = &storage.Pagination{PageSize: tt.pageSize}
			}
			reader := new(tracestoremocks.Reader)
			var got tracestore.SpanQueryParams
			reader.On("FindSpans", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				got = args.Get(1).(tracestore.SpanQueryParams)
			}).Return(spanSequence(nil, nil)).Once()

			err := NewHandler(reader, nil, nil).FindSpans(&storage.FindSpansRequest{Query: query}, &spanStream{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Pagination.PageSize)
			assert.Equal(t, start, got.StartTimeMin)
			assert.Equal(t, end, got.StartTimeMax)
			reader.AssertExpectations(t)
		})
	}
}
