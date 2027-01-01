// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package v1adapter

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	spanstoremocks "github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// Badger and any other v1 reader reach GetTraces through this adapter. It must refuse
// more than tracestore.MaxSearchDepth ids before calling spanstore.Reader.GetTrace, and
// it must call GetTrace once per distinct trace id.

func TestTraceReader_GetTraces_RejectsOversizedIDListBeforeRead(t *testing.T) {
	spanReader := new(spanstoremocks.Reader)
	var calls int
	spanReader.On("GetTrace", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		calls++
	}).Return(oneSpanTrace(), nil)

	n, err := collectAdapted(NewTraceReader(spanReader).GetTraces(
		context.Background(),
		repeatAdapted(pcommon.TraceID{1}, int(tracestore.MaxSearchDepth)+1)...,
	))
	require.ErrorContains(t, err, "10000")
	require.Zero(t, n)
	require.Zero(t, calls, "an oversized id list must not call the v1 reader")
}

func TestTraceReader_GetTraces_LoadsEachDistinctIDOnce(t *testing.T) {
	spanReader := new(spanstoremocks.Reader)
	var calls int
	spanReader.On("GetTrace", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		calls++
	}).Return(oneSpanTrace(), nil)

	start := time.Unix(10, 0).UTC()
	end := start.Add(time.Minute)
	params := repeatAdaptedAt(pcommon.TraceID{1}, 12, start, end)
	params = append(params, repeatAdaptedAt(pcommon.TraceID{2}, 12, start.Add(time.Second), end.Add(time.Second))...)

	n, err := collectAdapted(NewTraceReader(spanReader).GetTraces(context.Background(), params...))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, 2, calls)
}

func TestTraceReader_GetTraces_DuplicateIDsAtTheCapAreOneRead(t *testing.T) {
	spanReader := new(spanstoremocks.Reader)
	var calls int
	spanReader.On("GetTrace", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		calls++
	}).Return(oneSpanTrace(), nil)

	n, err := collectAdapted(NewTraceReader(spanReader).GetTraces(
		context.Background(),
		repeatAdapted(pcommon.TraceID{3}, int(tracestore.MaxSearchDepth))...,
	))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 1, calls)
}

func oneSpanTrace() *model.Trace {
	return &model.Trace{Spans: []*model.Span{{
		TraceID:       model.NewTraceID(0, 1),
		SpanID:        model.SpanID(1),
		OperationName: "op",
		Process:       &model.Process{ServiceName: "svc"},
	}}}
}

func repeatAdapted(id pcommon.TraceID, n int) []tracestore.GetTraceParams {
	return repeatAdaptedAt(id, n, time.Time{}, time.Time{})
}

func repeatAdaptedAt(id pcommon.TraceID, n int, start, end time.Time) []tracestore.GetTraceParams {
	params := make([]tracestore.GetTraceParams, n)
	for i := range params {
		params[i] = tracestore.GetTraceParams{TraceID: id, Start: start, End: end}
	}
	return params
}

func collectAdapted(seq func(yield func([]ptrace.Traces, error) bool)) (int, error) {
	var n int
	for batch, err := range seq {
		if err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}
