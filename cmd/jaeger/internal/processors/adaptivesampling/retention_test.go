// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adaptivesampling

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/storagetest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/remotesampling"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy/adaptive"
	cassession "github.com/jaegertracing/jaeger/internal/storage/cassandra"
	v1storage "github.com/jaegertracing/jaeger/internal/storage/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore"
	v1cassandra "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	v2cassandra "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// TestOTLPRootSpansCannotGrowSamplingSnapshots sends root spans, with a new
// operation name on each span, through the adaptive-sampling processor wired
// the way cmd/jaeger/config-cassandra.yaml wires it: the processor is on the
// traces pipeline, remote sampling uses the Cassandra sampling store, and
// the receivers in that file do not name an authenticator. One interval must
// not retain every distinct name, and a larger interval must not retain more
// names than the smaller one. The leader reads each snapshot back on the
// next calculation, so an uncapped snapshot is also an uncapped allocation.
func TestOTLPRootSpansCannotGrowSamplingSnapshots(t *testing.T) {
	cfg, err := os.ReadFile("../../../config-cassandra.yaml")
	require.NoError(t, err)
	require.Contains(t, string(cfg), "adaptive_sampling")
	require.Contains(t, string(cfg), "sampling_store: some_storage")

	const small = 40
	const large = 120
	synctest.Test(t, func(t *testing.T) {
		session, stop := startCassandraSamplingPipeline(t)
		defer stop()

		_, err := session.processor.processTraces(context.Background(), rootSpans("wavea", small))
		require.NoError(t, err)
		time.Sleep(session.interval + time.Millisecond)
		synctest.Wait()

		_, err = session.processor.processTraces(context.Background(), rootSpans("waveb", large))
		require.NoError(t, err)
		time.Sleep(session.interval + time.Millisecond)
		synctest.Wait()

		smallPayload, ok := session.payloadContaining("wavea-")
		require.True(t, ok, "operation names from spans were not written to operation_throughput")
		largePayload, ok := session.payloadContaining("waveb-")
		require.True(t, ok, "operation names from the second interval were not written")
		smallCount := snapshotLines(smallPayload)
		largeCount := snapshotLines(largePayload)
		require.Equal(t, smallCount, largeCount, "snapshot size followed the number of distinct operation names in the interval")
		require.Less(t, smallCount, small, "snapshot kept every attacker-chosen operation name")

		loaded, err := session.store.GetThroughput(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.Less(t, len(loaded), small+large, "GetThroughput materialized every name from both intervals")
		require.NotEmpty(t, loaded)
	})
}

func rootSpans(prefix string, n int) ptrace.Traces {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "attacker")
	spans := rs.ScopeSpans().AppendEmpty().Spans()
	for i := range n {
		span := spans.AppendEmpty()
		span.SetName(fmt.Sprintf("%s-%d", prefix, i))
		var traceID pcommon.TraceID
		traceID[0] = prefix[0]
		traceID[1] = byte(i)
		traceID[2] = byte(i >> 8)
		traceID[15] = 1
		span.SetTraceID(traceID)
		var spanID pcommon.SpanID
		spanID[0] = byte(i)
		spanID[1] = byte(i >> 8)
		spanID[7] = prefix[0]
		span.SetSpanID(spanID)
		span.Attributes().PutStr("sampler.type", "probabilistic")
		span.Attributes().PutDouble("sampler.param", 0.5)
	}
	return traces
}

func snapshotLines(payload string) int {
	n := 0
	for _, line := range strings.Split(payload, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func startCassandraSamplingPipeline(t *testing.T) (*pipelineSession, func()) {
	t.Helper()
	session := &pipelineSession{}
	v1 := v1cassandra.NewFactory()
	setUnexported(v1, "session", cassession.Session(session))
	setUnexported(v1, "metricsFactory", metrics.NullFactory)
	setUnexported(v1, "logger", zap.NewNop())
	v2 := &v2cassandra.Factory{}
	setUnexported(v2, "v1Factory", v1)
	setUnexported(v2, "logger", zap.NewNop())
	setUnexported(v2, "metricsFactory", metrics.NullFactory)

	interval := time.Second
	opts := adaptive.DefaultOptions()
	opts.CalculationInterval = interval
	opts.Delay = 0
	opts.AggregationBuckets = 4

	storageHost := storagetest.NewStorageHost().WithExtension(jaegerstorage.ID, retentionStorageExt{factory: v2})
	ext, err := remotesampling.NewFactory().Create(
		context.Background(),
		extension.Settings{
			ID: remotesampling.ID,
			TelemetrySettings: component.TelemetrySettings{
				Logger:         zap.NewNop(),
				TracerProvider: nooptrace.NewTracerProvider(),
				MeterProvider:  noopmetric.NewMeterProvider(),
			},
		},
		&remotesampling.Config{
			Adaptive: configoptional.Some(remotesampling.AdaptiveConfig{
				SamplingStore: "some_storage",
				Options:       opts,
			}),
		},
	)
	require.NoError(t, err)
	require.NoError(t, ext.Start(context.Background(), storageHost))

	processor := newTraceProcessor(Config{}, component.TelemetrySettings{
		Logger:         zap.NewNop(),
		TracerProvider: nooptrace.NewTracerProvider(),
		MeterProvider:  noopmetric.NewMeterProvider(),
	})
	samplingHost := storagetest.NewStorageHost().WithExtension(remotesampling.ID, ext)
	require.NoError(t, processor.start(context.Background(), samplingHost))
	parts, err := remotesampling.GetAdaptiveSamplingComponents(samplingHost)
	require.NoError(t, err)
	session.processor = processor
	session.store = parts.SamplingStore
	session.interval = interval

	// Park the leader-election and aggregation goroutines so the next sleep
	// is the first calculation after the spans are recorded.
	synctest.Wait()

	stop := func() {
		require.NoError(t, processor.close(context.Background()))
		require.NoError(t, ext.Shutdown(context.Background()))
		synctest.Wait()
	}
	return session, stop
}

func setUnexported(target any, name string, value any) {
	field := reflect.ValueOf(target).Elem().FieldByName(name)
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}

type retentionStorageExt struct {
	factory tracestore.Factory
}

func (retentionStorageExt) Start(context.Context, component.Host) error { return nil }

func (retentionStorageExt) Shutdown(context.Context) error { return nil }

func (retentionStorageExt) TenancyOptions() tenancy.Options { return tenancy.Options{} }

func (e retentionStorageExt) TraceStorageFactory(name string) (tracestore.Factory, error) {
	if name != "some_storage" {
		return nil, fmt.Errorf("storage %s not found", name)
	}
	return e.factory, nil
}

func (retentionStorageExt) MetricStorageFactory(string) (v1storage.MetricStoreFactory, error) {
	return nil, fmt.Errorf("no metric storage")
}

// pipelineSession is the Cassandra session behind the sampling store the
// extension built. It keeps every throughput payload the store writes and
// returns those payloads from the store's reads, with no retention of its own.
type pipelineSession struct {
	mu        sync.Mutex
	payloads  []timedPayload
	processor *traceProcessor
	store     samplingstore.Store
	interval  time.Duration
}

type timedPayload struct {
	ts      gocql.UUID
	payload string
}

func (s *pipelineSession) payloadContaining(fragment string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found string
	ok := false
	for _, row := range s.payloads {
		if strings.Contains(row.payload, fragment) {
			found = row.payload
			ok = true
		}
	}
	return found, ok
}

func (s *pipelineSession) Query(stmt string, values ...any) cassession.Query {
	return &pipelineQuery{session: s, stmt: stmt, values: append([]any(nil), values...)}
}

func (*pipelineSession) Close() {}

type pipelineQuery struct {
	session *pipelineSession
	stmt    string
	values  []any
}

func (q *pipelineQuery) Exec() error {
	upper := strings.ToUpper(q.stmt)
	if strings.Contains(upper, "INSERT") && strings.Contains(upper, "OPERATION_THROUGHPUT") && len(q.values) >= 3 {
		ts, tsOK := q.values[1].(gocql.UUID)
		payload, payloadOK := q.values[2].(string)
		if tsOK && payloadOK {
			q.session.mu.Lock()
			q.session.payloads = append(q.session.payloads, timedPayload{ts: ts, payload: payload})
			q.session.mu.Unlock()
		}
	}
	return nil
}

func (q *pipelineQuery) String() string { return q.stmt }

func (*pipelineQuery) ScanCAS(_ ...any) (bool, error) { return true, nil }

func (q *pipelineQuery) Iter() cassession.Iterator {
	upper := strings.ToUpper(q.stmt)
	if strings.Contains(upper, "SELECT") && strings.Contains(upper, "OPERATION_THROUGHPUT") && len(q.values) >= 2 {
		start, startOK := q.values[0].(gocql.UUID)
		end, endOK := q.values[1].(gocql.UUID)
		if startOK && endOK {
			q.session.mu.Lock()
			defer q.session.mu.Unlock()
			var payloads []string
			for _, row := range q.session.payloads {
				written := row.ts.Time()
				if written.After(start.Time()) && !written.After(end.Time()) {
					payloads = append(payloads, row.payload)
				}
			}
			return &pipelineIter{payloads: payloads}
		}
	}
	return &pipelineIter{}
}

func (q *pipelineQuery) Bind(v ...any) cassession.Query {
	q.values = append([]any(nil), v...)
	return q
}

func (q *pipelineQuery) Consistency(cassession.Consistency) cassession.Query { return q }

func (q *pipelineQuery) PageSize(int) cassession.Query { return q }

type pipelineIter struct {
	payloads []string
	idx      int
}

func (it *pipelineIter) Scan(dest ...any) bool {
	if it.idx >= len(it.payloads) {
		return false
	}
	if len(dest) > 0 {
		if ptr, ok := dest[0].(*string); ok {
			*ptr = it.payloads[it.idx]
		}
	}
	it.idx++
	return true
}

func (*pipelineIter) Close() error { return nil }
