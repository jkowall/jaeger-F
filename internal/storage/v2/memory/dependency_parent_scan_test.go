// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"encoding/binary"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	conventions "github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// maxScanGrowth is how much slower a dependency query of 4x as many spans may
// be. One pass that resolves each parent from a map grows by about 4x. Scanning
// the whole trace again for every child grows by about 16x, and the disabled
// service-hops path grows by more than that.
const maxScanGrowth = 8.0

// TestDependencyQueryWithServiceHopsDisabledStaysLinear stores one wide trace,
// the shape produced by repeated collector writes of the same trace id, and
// queries dependencies while jaeger.storage.dependencies.serviceHops is off.
// The query has to return the cross-service call count and finish in time that
// grows with the span count, not with its square. It also has to let a writer
// proceed: storeTraces takes the tenant write lock, and the scan holds the
// matching read lock until it returns.
func TestDependencyQueryWithServiceHopsDisabledStaysLinear(t *testing.T) {
	testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)

	small := measureDependencyScan(t, 8_000)
	large := measureDependencyScan(t, 32_000)

	t.Logf("8000 spans: scan %s, writer blocked %s; 32000 spans: scan %s, writer blocked %s",
		small.scan, small.writerBlocked, large.scan, large.writerBlocked)
	require.Greater(t, small.scan, time.Duration(0))
	require.Lessf(t,
		float64(large.scan)/float64(small.scan),
		maxScanGrowth,
		"dependency scan grew from %s at 8000 spans to %s at 32000 spans",
		small.scan, large.scan,
	)
	require.Lessf(t,
		float64(large.writerBlocked)/float64(small.scan),
		maxScanGrowth,
		"a trace write stayed blocked for %s while the 32000-span scan ran (%s); the 8000-span scan was %s",
		large.writerBlocked, large.scan, small.scan,
	)
}

type dependencyScan struct {
	scan          time.Duration
	writerBlocked time.Duration
}

func measureDependencyScan(t *testing.T, childSpans int) dependencyScan {
	t.Helper()
	store, err := NewStore(Configuration{MaxTraces: 4})
	require.NoError(t, err)
	when := time.Now().UTC()
	// Two writes of one trace id, the way a receiver delivers a trace that does
	// not fit in a single export. The parent span is stored after the children,
	// so a search that starts at the first span walks every child before it
	// finds the parent.
	children, parent := wideCrossServiceTrace(childSpans, when)
	require.NoError(t, store.WriteTraces(context.Background(), children))
	require.NoError(t, store.WriteTraces(context.Background(), parent))

	query := depstore.QueryParameters{
		StartTime: when.Add(-time.Hour),
		EndTime:   when.Add(time.Hour),
	}
	tenant := store.getTenant("")

	var (
		links    []model.DependencyLink
		scanErr  error
		writeErr error
		result   dependencyScan
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		start := time.Now()
		links, scanErr = store.GetDependencies(context.Background(), query)
		result.scan = time.Since(start)
	}()
	go func() {
		defer wg.Done()
		// storeTraces blocks on the tenant write lock. Once the scan holds the
		// read lock, this write cannot finish until the scan does.
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if !tenant.mu.TryLock() {
				start := time.Now()
				writeErr = store.WriteTraces(context.Background(), probeTrace(when))
				result.writerBlocked = time.Since(start)
				return
			}
			tenant.mu.Unlock()
			runtime.Gosched()
		}
	}()
	wg.Wait()

	require.NoError(t, scanErr)
	require.NoError(t, writeErr)
	require.Equal(t, []model.DependencyLink{{
		Parent:    "frontend",
		Child:     "checkout",
		CallCount: uint64(childSpans),
	}}, links)
	return result
}

// wideCrossServiceTrace returns the child spans and, separately, the parent
// span of one trace. Writing the children first leaves the parent as the last
// span of the stored trace.
func wideCrossServiceTrace(childSpans int, when time.Time) (children, parent ptrace.Traces) {
	traceID := pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}
	var parentID pcommon.SpanID
	binary.BigEndian.PutUint64(parentID[:], uint64(childSpans+1))
	ts := pcommon.NewTimestampFromTime(when)

	children = ptrace.NewTraces()
	childRS := children.ResourceSpans().AppendEmpty()
	childRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "checkout")
	spans := childRS.ScopeSpans().AppendEmpty().Spans()
	spans.EnsureCapacity(childSpans)
	for i := 1; i <= childSpans; i++ {
		var id pcommon.SpanID
		binary.BigEndian.PutUint64(id[:], uint64(i))
		span := spans.AppendEmpty()
		span.SetTraceID(traceID)
		span.SetSpanID(id)
		span.SetParentSpanID(parentID)
		span.SetName("call")
		span.SetStartTimestamp(ts)
		span.SetEndTimestamp(ts)
	}

	parent = ptrace.NewTraces()
	parentRS := parent.ResourceSpans().AppendEmpty()
	parentRS.Resource().Attributes().PutStr(conventions.ServiceNameKey, "frontend")
	parentSpan := parentRS.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	parentSpan.SetTraceID(traceID)
	parentSpan.SetSpanID(parentID)
	parentSpan.SetName("request")
	parentSpan.SetStartTimestamp(ts)
	parentSpan.SetEndTimestamp(ts)
	return children, parent
}

func probeTrace(when time.Time) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(conventions.ServiceNameKey, "probe")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 2})
	span.SetSpanID(pcommon.SpanID{0, 0, 0, 0, 0, 0, 0, 1})
	span.SetName("probe")
	ts := pcommon.NewTimestampFromTime(when)
	span.SetStartTimestamp(ts)
	span.SetEndTimestamp(ts)
	return td
}
