// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/mocks"
)

// The Elasticsearch/OpenSearch v2 reader must refuse more than tracestore.MaxSearchDepth
// ids before it asks the core reader to search, and it must pass each distinct id once.
// core.SpanReader.GetTraces issues one multi-search entry per id it is given.

func TestTraceReader_GetTraces_RejectsOversizedIDListBeforeSearch(t *testing.T) {
	reader, got := esReader()
	id := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	_, err := collectES(reader.GetTraces(context.Background(), repeatES(id, int(tracestore.MaxSearchDepth)+1)...))
	require.ErrorContains(t, err, "10000")
	require.Empty(t, *got, "an oversized id list must not reach the core reader")
}

func TestTraceReader_GetTraces_LoadsEachDistinctIDOnce(t *testing.T) {
	reader, got := esReader()
	first := pcommon.TraceID{1}
	second := pcommon.TraceID{2}
	start := time.Unix(10, 0).UTC()
	params := repeatESAt(first, 8, start, start.Add(time.Minute))
	params = append(params, repeatESAt(second, 8, start.Add(time.Second), start.Add(time.Minute))...)

	_, err := collectES(reader.GetTraces(context.Background(), params...))
	require.NoError(t, err)
	require.Equal(t, []dbmodel.TraceID{dbmodel.TraceID(first.String()), dbmodel.TraceID(second.String())}, *got)
}

func TestTraceReader_GetTraces_DuplicateIDsAtTheCapAreOneSearch(t *testing.T) {
	reader, got := esReader()
	id := pcommon.TraceID{4}

	_, err := collectES(reader.GetTraces(context.Background(), repeatES(id, int(tracestore.MaxSearchDepth))...))
	require.NoError(t, err)
	require.Equal(t, []dbmodel.TraceID{dbmodel.TraceID(id.String())}, *got)
}

func esReader() (*TraceReader, *[]dbmodel.TraceID) {
	coreReader := &mocks.Reader{}
	got := &[]dbmodel.TraceID{}
	coreReader.On("GetTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		*got = args.Get(1).([]dbmodel.TraceID)
	}).Return([]dbmodel.Trace(nil), nil)
	return &TraceReader{spanReader: coreReader}, got
}

func repeatES(id pcommon.TraceID, n int) []tracestore.GetTraceParams {
	return repeatESAt(id, n, time.Time{}, time.Time{})
}

func repeatESAt(id pcommon.TraceID, n int, start, end time.Time) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, n)
	for i := range params {
		params[i] = tracestore.GetTraceParams{TraceID: id, Start: start, End: end}
	}
	return params
}

func collectES(seq func(yield func([]ptrace.Traces, error) bool)) (int, error) {
	var n int
	for batch, err := range seq {
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}
