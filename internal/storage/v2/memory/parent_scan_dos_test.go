// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// TestGetDependenciesParentLookupScalesLinearlyWhenGateDisabled fails while
// the legacy memory dependency reader scans every span of a trace to find
// each parent. The parent span is stored after its children, so each lookup
// walks the whole trace. Four times the spans is then about sixteen times
// the work. Indexing the loaded trace by span id keeps the same links and
// stays in the same band as the service-hops reader, which already walks
// the trace once.
func TestGetDependenciesParentLookupScalesLinearlyWhenGateDisabled(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)

	const (
		smallSpans = 1600
		largeSpans = 6400
	)
	small, _ := measureMemoryDependencies(t, smallSpans)
	large, links := measureMemoryDependencies(t, largeSpans)

	require.NoError(t, featuregate.GlobalRegistry().Set(servicehops.DependencyGraphGate.ID(), true))
	enabled, _ := measureMemoryDependencies(t, largeSpans)

	t.Logf("gate off: %d spans %s, %d spans %s (%.1fx); gate on %d spans %s",
		smallSpans, small, largeSpans, large, float64(large)/float64(small), largeSpans, enabled)

	require.ElementsMatch(t, []model.DependencyLink{{
		Parent:    "parent",
		Child:     "child",
		CallCount: uint64(largeSpans - 1),
	}}, links)
	// 4x spans is ~16x work for a repeated scan and ~4x for one index lookup
	// per span. 8 sits between those. The service-hops reader is the one-pass
	// budget on this machine; the legacy path has to stay within 6x of it.
	require.Less(t, float64(large)/float64(small), 8.0, "parent lookup grew faster than linearly")
	require.Less(t, large, enabled*6, "legacy lookup was much slower than one pass over the trace")
}

func measureMemoryDependencies(t *testing.T, spanCount int) (time.Duration, []model.DependencyLink) {
	t.Helper()
	start := time.Now().UTC().Truncate(time.Microsecond)
	store := writeMemoryTrace(t, memoryWideTrace(spanCount, start))
	began := time.Now()
	links, err := store.GetDependencies(context.Background(), depstore.QueryParameters{
		StartTime: start.Add(-time.Hour),
		EndTime:   start.Add(time.Hour),
	})
	elapsed := time.Since(began)
	require.NoError(t, err)
	require.NotEmpty(t, links)
	return elapsed, links
}

func writeMemoryTrace(t *testing.T, td ptrace.Traces) *Store {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 10})
	require.NoError(t, err)
	require.NoError(t, store.WriteTraces(context.Background(), td))
	return store
}

// memoryWideTrace is one trace of spanCount spans. Every span but the last is
// a child of the last span, and the last span is stored after the children,
// so a reader that walks the trace in storage order finds that parent at the end.
func memoryWideTrace(spanCount int, start time.Time) ptrace.Traces {
	td := ptrace.NewTraces()
	var traceID pcommon.TraceID
	traceID[15] = 1
	parentID := memorySpanID(uint64(spanCount))

	childRS := td.ResourceSpans().AppendEmpty()
	childRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "child")
	children := childRS.ScopeSpans().AppendEmpty().Spans()
	for i := 1; i < spanCount; i++ {
		span := children.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(memorySpanID(uint64(i)))
		span.SetParentSpanID(parentID)
		span.SetName("call")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}

	parentRS := td.ResourceSpans().AppendEmpty()
	parentRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "parent")
	parent := parentRS.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	parent.SetTraceID(traceID)
	parent.SetSpanID(parentID)
	parent.SetName("root")
	parent.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	parent.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	return td
}

func memorySpanID(id uint64) pcommon.SpanID {
	var sid pcommon.SpanID
	binary.BigEndian.PutUint64(sid[:], id)
	return sid
}
