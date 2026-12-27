// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/dependencystore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// maxScanGrowth is how much slower a dependency query of 4x as many spans may
// be. Resolving each parent from a map grows by about 4x. seekToSpan walks the
// trace from the first span for every child, which grows by about 16x.
const maxScanGrowth = 8.0

// TestBadgerDependencyQueryWithServiceHopsDisabledStaysLinear is the Badger
// copy of the memory store's repeated parent scan. GetDependencies loads the
// trace and then, while jaeger.storage.dependencies.serviceHops is off, looks
// up every span's parent by walking the trace from the start. The parent span
// is written with a later start time, so the trace iterator yields it last.
func TestBadgerDependencyQueryWithServiceHopsDisabledStaysLinear(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)

	small := measureBadgerDependencyScan(t, 2_000)
	large := measureBadgerDependencyScan(t, 8_000)

	require.Greater(t, small, time.Duration(0))
	require.Lessf(t,
		float64(large)/float64(small),
		maxScanGrowth,
		"badger dependency scan grew from %s at 2000 spans to %s at 8000 spans",
		small, large,
	)
}

func measureBadgerDependencyScan(t *testing.T, childSpans int) time.Duration {
	t.Helper()
	var elapsed time.Duration
	runFactoryTest(t, func(_ testing.TB, sw spanstore.Writer, dr dependencystore.Reader) {
		when := time.Now().UTC().Add(-time.Minute)
		writeWideBadgerTrace(t, sw, childSpans, when)
		end := when.Add(time.Hour)
		start := time.Now()
		links, err := dr.GetDependencies(context.Background(), end, 2*time.Hour)
		elapsed = time.Since(start)
		require.NoError(t, err)
		require.Equal(t, []model.DependencyLink{{
			Parent:    "frontend",
			Child:     "checkout",
			CallCount: uint64(childSpans),
		}}, links)
	})
	return elapsed
}

func writeWideBadgerTrace(t *testing.T, sw spanstore.Writer, childSpans int, when time.Time) {
	t.Helper()
	traceID := model.TraceID{Low: 1, High: 1}
	parentID := model.SpanID(childSpans + 1)
	for i := 1; i <= childSpans; i++ {
		err := sw.WriteSpan(context.Background(), &model.Span{
			TraceID:       traceID,
			SpanID:        model.SpanID(i),
			OperationName: "call",
			StartTime:     when,
			Duration:      time.Millisecond,
			Process:       &model.Process{ServiceName: "checkout"},
			References:    []model.SpanRef{model.NewChildOfRef(traceID, parentID)},
		})
		require.NoError(t, err)
	}
	err := sw.WriteSpan(context.Background(), &model.Span{
		TraceID:       traceID,
		SpanID:        parentID,
		OperationName: "request",
		// The primary key orders a trace by start time, then span id. A later
		// start time puts the parent after every child, so each lookup scans
		// the whole trace.
		StartTime: when.Add(time.Second),
		Duration:  time.Millisecond,
		Process:   &model.Process{ServiceName: "frontend"},
	})
	require.NoError(t, err)
}
