// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// These tests fail while a dependency query holds the memory store's tenant
// lock across the rebuild. See dependency_query_dos_test.go in the query
// package for the HTTP and gRPC callers of the same store.

const (
	mcpStoredTraces  = 100000
	mcpSpansPerTrace = 8
	mcpStallLimit    = 100 * time.Millisecond
)

func TestMCPGetDependenciesDoesNotStallSpanWrites(t *testing.T) {
	store, spanAt := loadMCPStore(t)
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	handler := NewGetDependenciesHandler(qs)
	windowStart := spanAt.Add(-30 * time.Second)
	windowEnd := spanAt.Add(30 * time.Second)

	requireMCPWriteNotStalled(t, store, func(ctx context.Context) error {
		_, _, err := handler(ctx, nil, types.GetDependenciesInput{
			StartTime: windowStart.Format(time.RFC3339Nano),
			EndTime:   windowEnd.Format(time.RFC3339Nano),
		})
		return err
	})
}

func TestMCPGetDependenciesCancelUnblocksSpanWrite(t *testing.T) {
	store, spanAt := loadMCPStore(t)
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	handler := NewGetDependenciesHandler(qs)
	windowStart := spanAt.Add(-30 * time.Second)
	windowEnd := spanAt.Add(30 * time.Second)

	requireMCPCancelUnblocks(t, store, func(ctx context.Context) error {
		_, _, err := handler(ctx, nil, types.GetDependenciesInput{
			StartTime: windowStart.Format(time.RFC3339Nano),
			EndTime:   windowEnd.Format(time.RFC3339Nano),
		})
		return err
	})
}

func requireMCPCancelUnblocks(t *testing.T, store *memory.Store, runQuery func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queryDone := make(chan struct{})
	go func() {
		_ = runQuery(ctx)
		close(queryDone)
	}()

	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	n := 0
	for {
		n++
		writeDone := make(chan struct{})
		go func(id int) {
			_ = store.WriteTraces(context.Background(), mcpChainTrace(0x0F000000+id, mcpSpanAt, 2))
			close(writeDone)
		}(n)

		select {
		case <-writeDone:
			select {
			case <-queryDone:
				return
			default:
			}
		case <-queryDone:
			<-writeDone
			return
		case <-time.After(50 * time.Millisecond):
			cancel()
			select {
			case <-writeDone:
				<-queryDone
				return
			case <-time.After(mcpStallLimit):
				<-writeDone
				<-queryDone
				t.Fatalf("span write still blocked %s after the MCP dependency request was canceled", mcpStallLimit)
			}
		case <-deadline.C:
			cancel()
			t.Fatal("dependency query did not finish")
		}
	}
}

func requireMCPWriteNotStalled(t *testing.T, store *memory.Store, runQuery func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queryDone := make(chan struct{})
	go func() {
		_ = runQuery(ctx)
		close(queryDone)
	}()

	deadline := time.Now().Add(2 * time.Minute)
	n := 0
	for time.Now().Before(deadline) {
		select {
		case <-queryDone:
			return
		default:
		}
		n++
		start := time.Now()
		err := store.WriteTraces(context.Background(), mcpChainTrace(0x0E000000+n, mcpSpanAt, 2))
		require.NoError(t, err)
		if waited := time.Since(start); waited > mcpStallLimit {
			<-queryDone
			t.Fatalf("span write blocked for %s during an MCP dependency query (limit %s)", waited, mcpStallLimit)
		}
	}
	t.Fatal("dependency query did not finish")
}

var (
	mcpStoreOnce sync.Once
	mcpStore     *memory.Store
	mcpSpanAt    time.Time
	errMCPLoad   error
)

func loadMCPStore(t *testing.T) (*memory.Store, time.Time) {
	t.Helper()
	mcpStoreOnce.Do(func() {
		mcpSpanAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		mcpStore, errMCPLoad = memory.NewStore(memory.Configuration{MaxTraces: 100000})
		if errMCPLoad != nil {
			return
		}
		for i := 0; i < mcpStoredTraces; i++ {
			if err := mcpStore.WriteTraces(context.Background(), mcpChainTrace(i, mcpSpanAt, mcpSpansPerTrace)); err != nil {
				errMCPLoad = err
				return
			}
		}
	})
	require.NoError(t, errMCPLoad)
	return mcpStore, mcpSpanAt
}

func mcpChainTrace(i int, when time.Time, spans int) ptrace.Traces {
	td := ptrace.NewTraces()
	var traceID pcommon.TraceID
	traceID[0] = byte(i >> 24)
	traceID[1] = byte(i >> 16)
	traceID[2] = byte(i >> 8)
	traceID[3] = byte(i)
	traceID[15] = 1
	var parent pcommon.SpanID
	for s := 0; s < spans; s++ {
		rs := td.ResourceSpans().AppendEmpty()
		service := "svc-a"
		if s%2 == 1 {
			service = "svc-b"
		}
		rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
		span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
		span.SetTraceID(traceID)
		var spanID pcommon.SpanID
		spanID[0] = byte(s + 1)
		spanID[1] = byte(i)
		span.SetSpanID(spanID)
		if s > 0 {
			span.SetParentSpanID(parent)
		}
		parent = spanID
		span.SetName("op")
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(when))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(when.Add(time.Millisecond)))
	}
	return td
}
