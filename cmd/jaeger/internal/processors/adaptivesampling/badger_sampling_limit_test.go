// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adaptivesampling

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	epmocks "github.com/jaegertracing/jaeger/internal/leaderelection/mocks"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy/adaptive"
	v1badger "github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/badger"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// TestProcessTracesRetainsOnlyBucketLimit sends root spans through the adaptive
// sampling processor into the Badger sampling store the storage extension
// creates. Service and operation names from those spans must not accumulate
// more throughput snapshots than the configured bucket limit.
func TestProcessTracesRetainsOnlyBucketLimit(t *testing.T) {
	cfg := *v1badger.DefaultConfig()
	cfg.Ephemeral = true
	factory, err := badger.NewFactory(cfg, telemetry.NoopSettings())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.Close())
	})

	const maxBuckets = 2
	store, err := factory.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	opts := adaptive.DefaultOptions()
	opts.CalculationInterval = 20 * time.Millisecond
	opts.AggregationBuckets = maxBuckets
	opts.BucketsForCalculation = 1
	opts.Delay = 0

	participant := &epmocks.ElectionParticipant{}
	participant.On("IsLeader").Return(true)
	agg, err := adaptive.NewAggregator(opts, zap.NewNop(), metrics.NullFactory, participant, store)
	require.NoError(t, err)
	agg.Start()

	processor := &traceProcessor{aggregator: agg}
	const spans = 6
	for i := range spans {
		_, err := processor.processTraces(context.Background(), rootTraces(fmt.Sprintf("pipe-svc-%d", i), fmt.Sprintf("pipe-op-%d", i)))
		require.NoError(t, err)
		time.Sleep(opts.CalculationInterval + 15*time.Millisecond)
	}
	require.NoError(t, processor.close(context.Background()))

	got, err := store.GetThroughput(time.Now().Add(-time.Minute), time.Now().Add(time.Second))
	require.NoError(t, err)
	require.LessOrEqual(t, len(got), maxBuckets, "processor kept throughput beyond the bucket limit")
	require.NotEmpty(t, got, "root spans did not produce a sampling snapshot")
}

func rootTraces(service, operation string) ptrace.Traces {
	traces := ptrace.NewTraces()
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr("service.name", service)
	span := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(operation)
	var traceID [16]byte
	var spanID [8]byte
	copy(traceID[:], service)
	copy(spanID[:], operation)
	span.SetTraceID(pcommon.TraceID(traceID))
	span.SetSpanID(pcommon.SpanID(spanID))
	span.Attributes().PutStr("sampler.type", "probabilistic")
	span.Attributes().PutStr("sampler.param", "0.5")
	now := time.Now()
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(now.Add(time.Millisecond)))
	return traces
}
