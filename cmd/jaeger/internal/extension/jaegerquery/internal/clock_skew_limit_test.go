// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jiter"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// extremeStartTimestamp is the smallest signed nanosecond timestamp: the high
// bit of the unsigned OTLP start-time field. AsTime converts it with int64,
// which is the most negative duration the clock-skew adjuster can compute.
const extremeStartTimestamp pcommon.Timestamp = 1 << 63

// TestGetTraceKeepsChildTimesWhenParentStartOverflowsClockSkew is the query
// path the all-in-one process runs for a trace read: the storage exporter's
// sanitizer, the memory store used by the default backend, then QueryService
// with the configured clock-skew limit. A parent span whose start time is the
// minimum signed nanosecond timestamp must not move a later span's start, end,
// or event times. That holds for the shipping limit (zero, which disables
// adjustment) and for a positive limit an operator sets.
func TestGetTraceKeepsChildTimesWhenParentStartOverflowsClockSkew(t *testing.T) {
	childStart := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	childDuration := 50 * time.Millisecond
	eventAt := childStart.Add(10 * time.Millisecond)

	limits := []struct {
		name string
		max  time.Duration
	}{
		{name: "shipping default", max: DefaultQueryOptions().MaxClockSkewAdjust},
		{name: "positive limit", max: time.Minute},
	}
	hosts := []struct {
		name        string
		parentHost  string
		childHost   string
		setHostAttr bool
	}{
		{name: "different hosts", parentHost: "attacker", childHost: "api", setHostAttr: true},
		{name: "no host attribute", setHostAttr: false},
	}

	for _, limit := range limits {
		for _, host := range hosts {
			t.Run(limit.name+"/"+host.name, func(t *testing.T) {
				traceID := pcommon.TraceID([16]byte{0x0a})
				parentID := pcommon.SpanID([8]byte{1})
				childID := pcommon.SpanID([8]byte{2})

				incoming := ptrace.NewTraces()
				appendSpan(incoming, spanSpec{
					traceID:   traceID,
					spanID:    parentID,
					start:     extremeStartTimestamp,
					end:       pcommon.NewTimestampFromTime(extremeStartTimestamp.AsTime().Add(time.Second)),
					host:      host.parentHost,
					setHost:   host.setHostAttr,
					eventTime: pcommon.Timestamp(0),
				})
				appendSpan(incoming, spanSpec{
					traceID:    traceID,
					spanID:     childID,
					parentID:   parentID,
					start:      pcommon.NewTimestampFromTime(childStart),
					end:        pcommon.NewTimestampFromTime(childStart.Add(childDuration)),
					host:       host.childHost,
					setHost:    host.setHostAttr,
					eventTime:  pcommon.NewTimestampFromTime(eventAt),
					eventNamed: true,
				})

				// The collector hands the exporter pdata. Round-trip the batch
				// through the OTLP protobuf the receiver unmarshals so the
				// timestamps are the ones a client put on the wire.
				wire, err := (&ptrace.ProtoMarshaler{}).MarshalTraces(incoming)
				require.NoError(t, err)
				decoded, err := (&ptrace.ProtoUnmarshaler{}).UnmarshalTraces(wire)
				require.NoError(t, err)

				// Same write the storage exporter performs when tenancy is off.
				stored := sanitizer.Sanitize(decoded)
				store, err := memory.NewStore(memory.Configuration{MaxTraces: 8}, tenancy.Options{})
				require.NoError(t, err)
				require.NoError(t, store.WriteTraces(context.Background(), stored))

				qs := querysvc.NewQueryService(store, store, querysvc.QueryServiceOptions{
					MaxClockSkewAdjust: limit.max,
				})
				params := querysvc.GetTraceParams{
					TraceIDs: []tracestore.GetTraceParams{{TraceID: traceID}},
				}

				rawTraces, err := jiter.FlattenWithErrors(qs.GetTraces(context.Background(), querysvc.GetTraceParams{
					TraceIDs:  params.TraceIDs,
					RawTraces: true,
				}))
				require.NoError(t, err)
				require.Len(t, rawTraces, 1)
				rawParent := mustSpan(t, rawTraces[0], parentID)
				require.Equal(t, extremeStartTimestamp, rawParent.StartTimestamp(),
					"the stored parent start time has to be the extreme timestamp the adjuster sees")
				rawChild := mustSpan(t, rawTraces[0], childID)
				require.Equal(t, pcommon.NewTimestampFromTime(childStart), rawChild.StartTimestamp())

				gotTraces, err := jiter.FlattenWithErrors(qs.GetTraces(context.Background(), params))
				require.NoError(t, err)
				require.Len(t, gotTraces, 1)
				gotChild := mustSpan(t, gotTraces[0], childID)

				require.True(t, childStart.Equal(gotChild.StartTimestamp().AsTime()),
					"child start time changed from %s to %s", childStart, gotChild.StartTimestamp().AsTime())
				require.True(t, childStart.Add(childDuration).Equal(gotChild.EndTimestamp().AsTime()),
					"child end time changed from %s to %s", childStart.Add(childDuration), gotChild.EndTimestamp().AsTime())
				require.Equal(t, 1, gotChild.Events().Len())
				require.True(t, eventAt.Equal(gotChild.Events().At(0).Timestamp().AsTime()),
					"child event time changed from %s to %s", eventAt, gotChild.Events().At(0).Timestamp().AsTime())
			})
		}
	}
}

type spanSpec struct {
	traceID    pcommon.TraceID
	spanID     pcommon.SpanID
	parentID   pcommon.SpanID
	start      pcommon.Timestamp
	end        pcommon.Timestamp
	host       string
	setHost    bool
	eventTime  pcommon.Timestamp
	eventNamed bool
}

func appendSpan(traces ptrace.Traces, spec spanSpec) {
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	if spec.setHost {
		resourceSpans.Resource().Attributes().PutStr(otelsemconv.HostIDKey, spec.host)
	}
	span := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(spec.traceID)
	span.SetSpanID(spec.spanID)
	span.SetParentSpanID(spec.parentID)
	span.SetStartTimestamp(spec.start)
	span.SetEndTimestamp(spec.end)
	span.SetName("span")
	if spec.eventNamed {
		event := span.Events().AppendEmpty()
		event.SetName("downstream")
		event.SetTimestamp(spec.eventTime)
	}
}

func mustSpan(t *testing.T, traces ptrace.Traces, id pcommon.SpanID) ptrace.Span {
	t.Helper()
	for _, resourceSpans := range traces.ResourceSpans().All() {
		for _, scopeSpans := range resourceSpans.ScopeSpans().All() {
			for _, span := range scopeSpans.Spans().All() {
				if span.SpanID() == id {
					return span
				}
			}
		}
	}
	t.Fatalf("span %s not in trace", id)
	return ptrace.Span{}
}
