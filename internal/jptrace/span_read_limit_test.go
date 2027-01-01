// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jptrace

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// TestAggregateTracesWithLimitStopsPulling checks that a positive span cap
// stops the producer. Truncating the trace after every batch has been decoded
// still forces the storage read that produced those batches.
func TestAggregateTracesWithLimitStopsPulling(t *testing.T) {
	const (
		maxSize = 2
		offered = 10
	)
	traceID := pcommon.TraceID{15: 1}
	pulled := 0
	seq := func(yield func([]ptrace.Traces, error) bool) {
		for i := 1; i <= offered; i++ {
			pulled++
			if !yield([]ptrace.Traces{oneSpanTrace(traceID, i)}, nil) {
				return
			}
		}
	}

	var retained int
	AggregateTracesWithLimit(seq, maxSize)(func(trace ptrace.Traces, err error) bool {
		require.NoError(t, err)
		retained += trace.SpanCount()
		return true
	})

	require.Positive(t, retained)
	require.LessOrEqual(t, retained, maxSize)
	require.LessOrEqual(t, pulled, maxSize+1)
	require.Less(t, pulled, offered)
}

func oneSpanTrace(traceID pcommon.TraceID, n int) ptrace.Traces {
	trace := ptrace.NewTraces()
	span := trace.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	var spanID pcommon.SpanID
	spanID[6] = byte(n >> 8)
	spanID[7] = byte(n)
	span.SetSpanID(spanID)
	span.SetName("GET /api")
	return trace
}
