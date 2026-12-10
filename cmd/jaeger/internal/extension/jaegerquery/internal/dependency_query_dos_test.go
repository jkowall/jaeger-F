// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/proto-gen/storage/v2"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/servicehops"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore"
	storagegrpc "github.com/jaegertracing/jaeger/internal/storage/v2/grpc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

// storedTraces is large enough that rebuilding the dependency graph from every
// trace holds the tenant lock well past writerStallLimit on the current
// implementation. The embedded all-in-one config caps the same store at
// 100000 traces, so this workload fits in the default deployment.
const (
	// storedTraces matches the embedded all-in-one memory cap. The service-hop
	// rebuild of that many traces holds the tenant lock for several times
	// writerStallLimit; the older parent-scan path holds it for less, but still
	// past the limit.
	storedTraces     = 100000
	spansPerTrace    = 8
	writerStallLimit = 100 * time.Millisecond
)

func TestDependencyQueryDoesNotStallSpanWrites(t *testing.T) {
	store, spanAt := loadStore(t)
	qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{})
	windowStart := spanAt.Add(-30 * time.Second)
	windowEnd := spanAt.Add(30 * time.Second)

	httpServer := newDependenciesServer(qs)
	defer httpServer.Close()

	v2Handler := NewGRPCHandler(qs, GRPCHandlerOptions{})
	v3Handler := &apiv3.Handler{QueryService: qs}
	storageHandler := storagegrpc.NewHandler(store, store, store)

	// A one-minute window is what a caller can send today. It is not a
	// pathological lookback: every stored span falls inside it, which is the
	// normal case for the memory store because it keeps only the newest traces.
	overlapping := depstore.QueryParameters{StartTime: windowStart, EndTime: windowEnd}

	t.Run("memory store", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := store.GetDependencies(ctx, overlapping)
			return err
		})
	})

	t.Run("memory store ten year window", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := store.GetDependencies(ctx, depstore.QueryParameters{
				StartTime: spanAt.Add(-10 * 365 * 24 * time.Hour),
				EndTime:   windowEnd,
			})
			return err
		})
	})

	t.Run("memory store window with no matching spans", func(t *testing.T) {
		// traceIsBetweenStartAndEnd walks every span of every trace before
		// AddTrace, and it does that while the tenant lock is held. A window
		// that matches nothing must not stall writers either.
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := store.GetDependencies(ctx, depstore.QueryParameters{
				StartTime: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
				EndTime:   time.Date(2000, 1, 1, 0, 1, 0, 0, time.UTC),
			})
			return err
		})
	})

	t.Run("memory store canceled request", func(t *testing.T) {
		requireCancelUnblocksSpanWrite(t, store, func(ctx context.Context) error {
			_, err := store.GetDependencies(ctx, overlapping)
			return err
		})
	})

	t.Run("service hops gate disabled", func(t *testing.T) {
		testutils.SetFeatureGate(t, servicehops.DependencyGraphGate, false)
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := store.GetDependencies(ctx, overlapping)
			return err
		})
	})

	t.Run("http one minute lookback", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			return getDependenciesHTTP(ctx, httpServer, windowEnd, 60*time.Second)
		})
	})

	t.Run("http default lookback", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			return getDependenciesHTTP(ctx, httpServer, windowEnd, 0)
		})
	})

	t.Run("http ten year lookback", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			return getDependenciesHTTP(ctx, httpServer, windowEnd, 10*365*24*time.Hour)
		})
	})

	t.Run("http canceled request", func(t *testing.T) {
		requireCancelUnblocksSpanWrite(t, store, func(ctx context.Context) error {
			return getDependenciesHTTP(ctx, httpServer, windowEnd, 60*time.Second)
		})
	})

	t.Run("grpc v2", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := v2Handler.GetDependencies(ctx, &api_v2.GetDependenciesRequest{
				StartTime: windowStart,
				EndTime:   windowEnd,
			})
			return err
		})
	})

	t.Run("grpc v3", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := v3Handler.GetDependencies(ctx, &api_v3.GetDependenciesRequest{
				StartTime: windowStart,
				EndTime:   windowEnd,
			})
			return err
		})
	})

	t.Run("remote storage grpc", func(t *testing.T) {
		requireSpanWriteNotStalled(t, store, func(ctx context.Context) error {
			_, err := storageHandler.GetDependencies(ctx, &storage.GetDependenciesRequest{
				StartTime: windowStart,
				EndTime:   windowEnd,
			})
			return err
		})
	})
}

// requireSpanWriteNotStalled fails when a dependency query keeps the tenant
// lock (the same lock span writes take) for longer than writerStallLimit.
// A query that returns without holding that lock, or that refuses the window
// before scanning, leaves every span write inside the limit.
func requireSpanWriteNotStalled(t *testing.T, store *memory.Store, runQuery func(context.Context) error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queryDone := make(chan struct{})
	go func() {
		_ = runQuery(ctx)
		close(queryDone)
	}()

	deadline := time.Now().Add(2 * time.Minute)
	payloadAt := 0
	for time.Now().Before(deadline) {
		select {
		case <-queryDone:
			return
		default:
		}
		payloadAt++
		waited, err := writeOneTrace(store, 0x0E000000+payloadAt)
		require.NoError(t, err)
		if waited > writerStallLimit {
			// The write already waited out the rebuild. Block until the query
			// releases the lock so later tests are not stuck behind it.
			<-queryDone
			t.Fatalf("span write blocked for %s during a dependency query (limit %s)", waited, writerStallLimit)
		}
	}
	t.Fatal("dependency query did not finish")
}

// requireCancelUnblocksSpanWrite fails when canceling the request leaves a
// span write blocked on the tenant lock. The dependency rebuild must stop
// holding that lock once the caller is gone.
func requireCancelUnblocksSpanWrite(t *testing.T, store *memory.Store, runQuery func(context.Context) error) {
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
	payloadAt := 0
	for {
		payloadAt++
		writeDone := make(chan struct{})
		go func(n int) {
			_, _ = writeOneTrace(store, 0x0F000000+n)
			close(writeDone)
		}(payloadAt)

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
			case <-time.After(writerStallLimit):
				<-writeDone
				<-queryDone
				t.Fatalf("span write still blocked %s after the dependency request was canceled", writerStallLimit)
			}
		case <-deadline.C:
			cancel()
			t.Fatal("dependency query did not finish")
		}
	}
}

func getDependenciesHTTP(ctx context.Context, server *httptest.Server, end time.Time, lookback time.Duration) error {
	url := fmt.Sprintf("%s/api/dependencies?endTs=%d", server.URL, end.UnixMilli())
	if lookback > 0 {
		url += fmt.Sprintf("&lookback=%d", lookback.Milliseconds())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dependencies status %s", resp.Status)
	}
	return nil
}

func newDependenciesServer(qs *querysvc.QueryService) *httptest.Server {
	handler := NewAPIHandler(qs)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	return httptest.NewServer(mux)
}

var (
	storeOnce sync.Once
	shared    *memory.Store
	spanAt    time.Time
	errLoad   error
)

func loadStore(t *testing.T) (*memory.Store, time.Time) {
	t.Helper()
	storeOnce.Do(func() {
		spanAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		shared, errLoad = memory.NewStore(memory.Configuration{MaxTraces: 100000})
		if errLoad != nil {
			return
		}
		errLoad = writeChainTraces(shared, spanAt, storedTraces, spansPerTrace)
	})
	require.NoError(t, errLoad)
	return shared, spanAt
}

func writeChainTraces(store *memory.Store, when time.Time, traces, spans int) error {
	for i := 0; i < traces; i++ {
		if err := store.WriteTraces(context.Background(), chainTrace(i, when, spans)); err != nil {
			return err
		}
	}
	return nil
}

func writeOneTrace(store *memory.Store, n int) (time.Duration, error) {
	start := time.Now()
	err := store.WriteTraces(context.Background(), chainTrace(n, spanAt, 2))
	return time.Since(start), err
}

func chainTrace(i int, when time.Time, spans int) ptrace.Traces {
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
