// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package badger

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	v1badger "github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const (
	// ordinarySpanCount is a trace a client can expect to read back whole.
	ordinarySpanCount = 48

	// abusiveSpanCount spans share one trace id. Each carries abusivePayload
	// bytes, so the attribute payload alone is twice readBudget and the
	// decoded trace is larger still. A read that decodes every stored span
	// cannot stay inside the budget. The numbers are the exhaustion bar for
	// this test, not a prescribed product limit: any cap that refuses or
	// stops before the decoded trace reaches the budget satisfies it.
	abusiveSpanCount = 2000
	abusivePayload   = 8 << 10

	// readBudget is the most heap one trace read may add. It is half the
	// abusive trace's attribute payload. Retaining every span, or decoding
	// every span and then returning an error, lands above it. A read that
	// stops before the decoded trace reaches this size stays under it.
	readBudget = abusiveSpanCount * abusivePayload / 2
)

// TestTraceReadRejectsUnboundedSpanMaterialization is the security property
// for Badger trace reads. Spans that share a trace id and use distinct span
// ids are stored as separate rows. Reading that trace id, through the v1
// reader and through the v2 reader the query service uses, must not decode
// every row into memory.
//
// The check runs in a child process so heap growth is not mixed with other
// tests in this package.
func TestTraceReadRejectsUnboundedSpanMaterialization(t *testing.T) {
	if os.Getenv("JAEGER_BADGER_SPAN_BUDGET") != "child" {
		cmd := exec.Command(os.Args[0],
			"-test.run=^TestTraceReadRejectsUnboundedSpanMaterialization$",
			"-test.count=1",
			"-test.v",
			"-test.timeout=3m",
		)
		cmd.Env = append(os.Environ(), "JAEGER_BADGER_SPAN_BUDGET=child")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Badger trace read materialized spans without a bound:\n%s", out)
		}
		return
	}

	store := openBadger(t)
	writer, err := store.CreateTraceWriter()
	require.NoError(t, err)
	reader, err := store.CreateTraceReader()
	require.NoError(t, err)
	v1Reader, err := store.v1Factory.CreateSpanReader()
	require.NoError(t, err)

	distinctTrace := pcommon.TraceID{1}
	writeSpans(t, writer, distinctTrace, 2, 8, distinctSpanIDs)
	requireReturnedSpans(t, v1Reader, reader, distinctTrace, 2)

	// The primary key includes the span id, so a second span id is another
	// row. The same span id and start time replace the previous row.
	replacedTrace := pcommon.TraceID{2}
	sameSpanID := func(int) pcommon.SpanID { return spanID(1) }
	writeSpans(t, writer, replacedTrace, 1, 8, sameSpanID)
	writeSpans(t, writer, replacedTrace, 1, 8, sameSpanID)
	requireReturnedSpans(t, v1Reader, reader, replacedTrace, 1)

	ordinaryTrace := pcommon.TraceID{3}
	writeSpans(t, writer, ordinaryTrace, ordinarySpanCount, 8, distinctSpanIDs)
	requireReturnedSpans(t, v1Reader, reader, ordinaryTrace, ordinarySpanCount)

	abusiveTrace := pcommon.TraceID{4}
	writeSpans(t, writer, abusiveTrace, abusiveSpanCount, abusivePayload, distinctSpanIDs)
	runtime.GC()

	v1Alloc, v1Spans, v1Err := readV1(v1Reader, abusiveTrace)
	t.Logf("v1 GetTrace spans=%d err=%v heap=%d budget=%d", v1Spans, v1Err, v1Alloc, readBudget)

	runtime.GC()
	v2Alloc, v2Spans, v2Err := readV2(reader, abusiveTrace)
	t.Logf("v2 GetTraces spans=%d err=%v heap=%d budget=%d", v2Spans, v2Err, v2Alloc, readBudget)

	assertBoundedRead(t, "v1 GetTrace", v1Alloc, v1Spans, v1Err)
	assertBoundedRead(t, "v2 GetTraces", v2Alloc, v2Spans, v2Err)
}

func openBadger(t *testing.T) *Factory {
	t.Helper()
	cfg := *v1badger.DefaultConfig()
	cfg.Ephemeral = true
	cfg.SyncWrites = false
	cfg.MaintenanceInterval = time.Hour
	cfg.MetricsUpdateInterval = time.Hour

	store, err := NewFactory(cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, store.Close())
	})
	return store
}

func assertBoundedRead(t *testing.T, path string, heap uint64, spans int, err error) {
	t.Helper()
	if err == nil && spans >= abusiveSpanCount {
		t.Errorf("%s returned all %d stored spans", path, abusiveSpanCount)
	}
	if heap > uint64(readBudget) {
		t.Errorf("%s allocated %d bytes decoding one trace (budget %d); refusing after the spans are already decoded does not bound the read", path, heap, readBudget)
	}
}

func requireReturnedSpans(
	t *testing.T,
	v1Reader spanstore.Reader,
	reader tracestore.Reader,
	traceID pcommon.TraceID,
	want int,
) {
	t.Helper()
	_, spans, err := readV1(v1Reader, traceID)
	require.NoError(t, err)
	require.Equal(t, want, spans)

	_, spans, err = readV2(reader, traceID)
	require.NoError(t, err)
	require.Equal(t, want, spans)
}

func readV1(reader spanstore.Reader, traceID pcommon.TraceID) (uint64, int, error) {
	var (
		spans int
		err   error
	)
	heap := allocatedDuring(func() {
		tr, getErr := reader.GetTrace(context.Background(), spanstore.GetTraceParameters{
			TraceID: v1adapter.ToV1TraceID(traceID),
		})
		err = getErr
		if tr != nil {
			spans = len(tr.Spans)
		}
		runtime.KeepAlive(tr)
	})
	return heap, spans, err
}

// allocatedDuring reports heap growth of fn with GC paused, so spans that were
// decoded and then discarded are still counted.
func allocatedDuring(fn func()) uint64 {
	runtime.GC()
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc < before.HeapAlloc {
		return 0
	}
	return after.HeapAlloc - before.HeapAlloc
}

func readV2(reader tracestore.Reader, traceID pcommon.TraceID) (uint64, int, error) {
	var (
		spans int
		err   error
		held  []ptrace.Traces
	)
	heap := allocatedDuring(func() {
		seq := reader.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID})
		seq(func(chunk []ptrace.Traces, chunkErr error) bool {
			if chunkErr != nil {
				err = chunkErr
				return false
			}
			held = append(held, chunk...)
			for _, tr := range chunk {
				spans += tr.SpanCount()
			}
			return true
		})
		runtime.KeepAlive(held)
	})
	return heap, spans, err
}

type spanIDFunc func(i int) pcommon.SpanID

func distinctSpanIDs(i int) pcommon.SpanID {
	return spanID(i + 1)
}

func spanID(n int) pcommon.SpanID {
	var id pcommon.SpanID
	binary.BigEndian.PutUint64(id[:], uint64(n))
	return id
}

func writeSpans(
	t *testing.T,
	writer tracestore.Writer,
	traceID pcommon.TraceID,
	count int,
	payload int,
	idOf spanIDFunc,
) {
	t.Helper()
	const batchSize = 100
	body := strings.Repeat("x", payload)
	start := pcommon.NewTimestampFromTime(time.Unix(1_700_000_000, 0).UTC())
	for offset := 0; offset < count; offset += batchSize {
		limit := min(offset+batchSize, count)
		td := ptrace.NewTraces()
		rs := td.ResourceSpans().AppendEmpty()
		rs.Resource().Attributes().PutStr("service.name", "checkout")
		ss := rs.ScopeSpans().AppendEmpty()
		for i := offset; i < limit; i++ {
			span := ss.Spans().AppendEmpty()
			span.SetTraceID(traceID)
			span.SetSpanID(idOf(i))
			span.SetName("charge")
			span.SetStartTimestamp(start)
			span.Attributes().PutStr("payload", body)
		}
		err := writer.WriteTraces(context.Background(), sanitizer.Sanitize(td))
		require.NoError(t, err)
	}
}
