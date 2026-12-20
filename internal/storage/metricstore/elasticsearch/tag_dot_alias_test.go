// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	estore "github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
)

// The span-kind metric aggregation reads the same elevated field the trace
// writer builds for span.kind. An attribute whose key is that field name must
// not occupy it, or a span that never set a span kind is counted as one.

func TestSpanKindMetricQueryDoesNotMatchAliasedAttribute(t *testing.T) {
	const replacement = "@"
	alias := strings.ReplaceAll(model.SpanKindKey, ".", replacement)
	require.NotEqual(t, model.SpanKindKey, alias)

	kindField := soleTagField(t, writeKindAttribute(t, replacement, model.SpanKindKey))
	aliasField := soleTagField(t, writeKindAttribute(t, replacement, alias))
	cfg := config.Configuration{}
	cfg.Indices.Spans.Tags.DotReplacement = replacement
	query := NewQueryBuilder(nil, cfg, nil).BuildBoolQuery(
		metricstore.BaseQueryParameters{
			ServiceNames: []string{"frontend"},
			SpanKinds:    []string{"SPAN_KIND_SERVER"},
		},
		TimeRange{endTimeMillis: 1_000},
	)
	source, err := query.Source()
	require.NoError(t, err)
	metricField := termsField(t, source, "tag.")
	t.Run("stored fields", func(t *testing.T) {
		require.NotEqual(t, kindField, aliasField, "span.kind and its dot-replacement alias were stored as one field")
	})
	t.Run("metric query", func(t *testing.T) {
		require.Equal(t, "tag."+kindField, metricField)
		require.NotEqual(t, "tag."+aliasField, metricField)
	})
}

func writeKindAttribute(t *testing.T, replacement, key string) json.RawMessage {
	t.Helper()
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	span.SetSpanID(pcommon.SpanID{1, 2, 3, 4, 5, 6, 7, 8})
	span.SetName("GET /orders")
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	span.Attributes().PutStr(key, "server")

	batch := &metricAliasBatchWriter{}
	writer := core.NewSpanWriter(core.SpanWriterParams{
		BatchWriter:       batch,
		Logger:            zap.NewNop(),
		MetricsFactory:    metricstest.NewFactory(0),
		ServiceOperations: core.NewServiceOperationStorage(nil, zap.NewNop(), time.Minute),
		AllTagsAsFields:   true,
		TagDotReplacement: replacement,
		SpanRotation:      indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
		ServiceRotation:   indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
	})
	require.NoError(t, writer.WriteSpans(t.Context(), estore.ToDBModel(sanitizer.Sanitize(td))))
	var body json.RawMessage
	for _, item := range batch.items {
		raw, ok := item.Body.(json.RawMessage)
		if !ok {
			continue
		}
		var probe struct {
			TraceID string `json:"traceID"`
		}
		require.NoError(t, json.Unmarshal(raw, &probe))
		if probe.TraceID == "" {
			continue
		}
		body = raw
	}
	require.NotNil(t, body)
	return body
}

func soleTagField(t *testing.T, body json.RawMessage) string {
	t.Helper()
	var doc struct {
		Tag map[string]any `json:"tag"`
	}
	require.NoError(t, json.Unmarshal(body, &doc))
	require.Len(t, doc.Tag, 1)
	var key string
	for found := range doc.Tag {
		key = found
	}
	return key
}

func termsField(t *testing.T, src any, prefix string) string {
	t.Helper()
	var found string
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			for field := range value {
				if strings.HasPrefix(field, prefix) && !strings.HasPrefix(field, "tags.") {
					require.Empty(t, found, "more than one elevated terms field")
					found = field
				}
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(src)
	require.NotEmpty(t, found)
	return found
}

type metricAliasBatchWriter struct {
	items []esclient.BulkItem
}

func (w *metricAliasBatchWriter) WriteBatch(_ context.Context, items []esclient.BulkItem) error {
	w.items = append(w.items, items...)
	return nil
}
