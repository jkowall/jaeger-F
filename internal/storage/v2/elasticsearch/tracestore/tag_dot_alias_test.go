// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
)

// These tests pin the tags-as-fields encoding. A dotted attribute key and the
// same key with the configured dot-replacement character already in it must
// stay different attributes through the storage exporter's sanitizer, the
// OTLP-to-document conversion, the bulk document, a read of that document, and
// every search that names the key. They fail while the writer only replaces
// dots and the reader and the queries turn every replacement character back
// into a dot.

func TestElevatedAttributeKeysDoNotAlias(t *testing.T) {
	const (
		dottedValue = "from-dotted-key"
		aliasValue  = "from-alias-key"
	)
	cases := []struct {
		name        string
		replacement string
		allFields   bool
		dotted      string
		alias       string
	}{
		{
			name:        "every attribute, at sign",
			replacement: "@",
			allFields:   true,
			dotted:      "http.method",
			alias:       "http@method",
		},
		{
			name:        "every attribute, custom replacement",
			replacement: "!",
			allFields:   true,
			dotted:      "http.method",
			alias:       "http!method",
		},
		{
			name:        "replacement character beside a real dot",
			replacement: "@",
			allFields:   true,
			dotted:      "http.method@extra",
			alias:       "http@method.extra",
		},
		{
			name:        "a dot and the replacement character",
			replacement: "@",
			allFields:   true,
			dotted:      ".",
			alias:       "@",
		},
		{
			name:        "include list names both keys",
			replacement: "@",
			allFields:   false,
			dotted:      "http.method",
			alias:       "http@method",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dottedDoc := writeElevated(t, tc.replacement, tc.allFields, tc.dotted, tc.alias, []attr{{tc.dotted, dottedValue}})
			aliasDoc := writeElevated(t, tc.replacement, tc.allFields, tc.dotted, tc.alias, []attr{{tc.alias, aliasValue}})
			bothDoc := writeElevated(t, tc.replacement, tc.allFields, tc.dotted, tc.alias, []attr{
				{tc.dotted, dottedValue},
				{tc.alias, aliasValue},
			})

			dottedKey := soleObjectKey(t, dottedDoc, "tag")
			aliasKey := soleObjectKey(t, aliasDoc, "tag")
			t.Run("stored fields", func(t *testing.T) {
				require.NotEqual(t, dottedKey, aliasKey, "distinct attribute keys were stored as one Elasticsearch field")
				require.Equal(t, dottedValue, objectMap(t, bothDoc, "tag")[dottedKey])
				require.Equal(t, aliasValue, objectMap(t, bothDoc, "tag")[aliasKey])
			})
			t.Run("read", func(t *testing.T) {
				require.Equal(t, map[string]string{tc.dotted: dottedValue}, readSpanAttributes(t, tc.replacement, dottedDoc))
				require.Equal(t, map[string]string{tc.alias: aliasValue}, readSpanAttributes(t, tc.replacement, aliasDoc))
				require.Equal(t, map[string]string{
					tc.dotted: dottedValue,
					tc.alias:  aliasValue,
				}, readSpanAttributes(t, tc.replacement, bothDoc))
			})
			t.Run("search", func(t *testing.T) {
				assertSearchMatchesStoredKey(t, tc.replacement, tc.dotted, dottedKey, tc.alias, aliasKey)
			})
		})
	}
}

func TestResourceAttributeKeysDoNotAlias(t *testing.T) {
	const (
		replacement = "@"
		dotted      = "service.version"
		alias       = "service@version"
		dottedValue = "from-dotted-resource"
		aliasValue  = "from-alias-resource"
	)
	dottedDoc := writeElevatedResource(t, replacement, []attr{{dotted, dottedValue}})
	aliasDoc := writeElevatedResource(t, replacement, []attr{{alias, aliasValue}})
	bothDoc := writeElevatedResource(t, replacement, []attr{{dotted, dottedValue}, {alias, aliasValue}})

	dottedKey := soleObjectKey(t, dottedDoc, "process.tag")
	aliasKey := soleObjectKey(t, aliasDoc, "process.tag")
	t.Run("stored fields", func(t *testing.T) {
		require.NotEqual(t, dottedKey, aliasKey, "distinct resource keys were stored as one Elasticsearch field")
		require.Equal(t, dottedValue, objectMap(t, bothDoc, "process.tag")[dottedKey])
		require.Equal(t, aliasValue, objectMap(t, bothDoc, "process.tag")[aliasKey])
	})
	t.Run("read", func(t *testing.T) {
		require.Equal(t, map[string]string{dotted: dottedValue}, readResourceAttributes(t, replacement, dottedDoc))
		require.Equal(t, map[string]string{alias: aliasValue}, readResourceAttributes(t, replacement, aliasDoc))
		require.Equal(t, map[string]string{dotted: dottedValue, alias: aliasValue}, readResourceAttributes(t, replacement, bothDoc))
	})

	t.Run("equality", func(t *testing.T) {
		dottedQuery := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
			return p.Resource().Attr(dotted).Eq(dottedValue)
		})
		aliasQuery := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
			return p.Resource().Attr(alias).Eq(aliasValue)
		})
		require.NotEqual(t, elevatedLeaves(t, dottedQuery, "process.tag."), elevatedLeaves(t, aliasQuery, "process.tag."),
			"a search for either resource key queries the same Elasticsearch field")
		require.Equal(t, []string{dottedKey}, elevatedLeaves(t, dottedQuery, "process.tag."))
		require.Equal(t, []string{aliasKey}, elevatedLeaves(t, aliasQuery, "process.tag."))
		require.Equal(t, []string{dotted}, nestedKeyValues(t, dottedQuery))
		require.Equal(t, []string{alias}, nestedKeyValues(t, aliasQuery))
	})
	t.Run("exists", func(t *testing.T) {
		dottedExists := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
			return p.Resource().Attr(dotted).Exists()
		})
		aliasExists := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
			return p.Resource().Attr(alias).Exists()
		})
		require.NotEqual(t, elevatedLeaves(t, dottedExists, "process.tag."), elevatedLeaves(t, aliasExists, "process.tag."),
			"a search for either resource key queries the same Elasticsearch field")
		require.Equal(t, []string{dottedKey}, elevatedLeaves(t, dottedExists, "process.tag."))
		require.Equal(t, []string{aliasKey}, elevatedLeaves(t, aliasExists, "process.tag."))
	})
}

func TestEventAttributesAreNotRewritten(t *testing.T) {
	const (
		replacement = "@"
		dotted      = "http.method"
		alias       = "http@method"
	)
	body := writeElevatedEvents(t, replacement, []attr{{dotted, "event-dotted"}, {alias, "event-alias"}})
	events := readEvents(t, replacement, body)
	require.Equal(t, []map[string]string{{
		dotted: "event-dotted",
		alias:  "event-alias",
	}}, events)

	query := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
		return p.Event().Attr(dotted).Eq("event-dotted")
	})
	require.Empty(t, elevatedLeaves(t, query, "tag.", "process.tag."))
	require.Equal(t, []string{dotted}, nestedKeyValues(t, query))
}

type attr struct {
	key   string
	value string
}

func assertSearchMatchesStoredKey(t *testing.T, replacement, dotted, dottedField, alias, aliasField string) {
	t.Helper()
	searches := []struct {
		name  string
		build func(builder.Predicate, string, string) *expression.Call
	}{
		{"equality", func(p builder.Predicate, key, value string) *expression.Call {
			return p.Span().Attr(key).Eq(value)
		}},
		{"exists", func(p builder.Predicate, key, _ string) *expression.Call {
			return p.Span().Attr(key).Exists()
		}},
		{"regex", func(p builder.Predicate, key, _ string) *expression.Call {
			return p.Span().Attr(key).Matches("from-.*")
		}},
		{"membership", func(p builder.Predicate, key, value string) *expression.Call {
			return p.Span().Attr(key).In(value)
		}},
		{"unqualified", func(p builder.Predicate, key, value string) *expression.Call {
			return p.Attr(key).Eq(value)
		}},
	}
	t.Run("legacy tag", func(t *testing.T) {
		dottedQuery := legacyTagQuery(t, replacement, dotted, "from-dotted-key")
		aliasQuery := legacyTagQuery(t, replacement, alias, "from-alias-key")
		require.NotEqual(t, elevatedLeaves(t, dottedQuery, "tag.", "process.tag."), elevatedLeaves(t, aliasQuery, "tag.", "process.tag."),
			"a search for either key queries the same Elasticsearch field")
		require.Equal(t, []string{dottedField}, elevatedLeaves(t, dottedQuery, "tag.", "process.tag."))
		require.Equal(t, []string{aliasField}, elevatedLeaves(t, aliasQuery, "tag.", "process.tag."))
		require.Equal(t, []string{dotted}, nestedKeyValues(t, dottedQuery))
		require.Equal(t, []string{alias}, nestedKeyValues(t, aliasQuery))
	})
	for _, search := range searches {
		t.Run(search.name, func(t *testing.T) {
			dottedQuery := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
				return search.build(p, dotted, "from-dotted-key")
			})
			aliasQuery := filterQuery(t, replacement, func(p builder.Predicate) *expression.Call {
				return search.build(p, alias, "from-alias-key")
			})
			require.NotEqual(t, elevatedLeaves(t, dottedQuery, "tag.", "process.tag."), elevatedLeaves(t, aliasQuery, "tag.", "process.tag."),
				"a search for either key queries the same Elasticsearch field")
			require.Equal(t, []string{dottedField}, elevatedLeaves(t, dottedQuery, "tag.", "process.tag."))
			require.Equal(t, []string{aliasField}, elevatedLeaves(t, aliasQuery, "tag.", "process.tag."))
			require.Equal(t, []string{dotted}, nestedKeyValues(t, dottedQuery))
			require.Equal(t, []string{alias}, nestedKeyValues(t, aliasQuery))
		})
	}
}

func writeElevated(t *testing.T, replacement string, allFields bool, dotted, alias string, spanAttrs []attr) json.RawMessage {
	t.Helper()
	return writeDocument(t, replacement, allFields, []string{dotted, alias}, spanAttrs, nil, nil)
}

func writeElevatedResource(t *testing.T, replacement string, resourceAttrs []attr) json.RawMessage {
	t.Helper()
	keys := make([]string, len(resourceAttrs))
	for i, attribute := range resourceAttrs {
		keys[i] = attribute.key
	}
	return writeDocument(t, replacement, true, keys, nil, resourceAttrs, nil)
}

func writeElevatedEvents(t *testing.T, replacement string, eventAttrs []attr) json.RawMessage {
	t.Helper()
	return writeDocument(t, replacement, true, nil, nil, nil, eventAttrs)
}

func writeDocument(
	t *testing.T,
	replacement string,
	allFields bool,
	include []string,
	spanAttrs, resourceAttrs, eventAttrs []attr,
) json.RawMessage {
	t.Helper()
	td := spanWithAttributes(spanAttrs, resourceAttrs, eventAttrs)
	batch := &recordingBatchWriter{}
	writer := core.NewSpanWriter(core.SpanWriterParams{
		BatchWriter:       batch,
		Logger:            zap.NewNop(),
		MetricsFactory:    metricstest.NewFactory(0),
		ServiceOperations: core.NewServiceOperationStorage(nil, zap.NewNop(), time.Minute),
		AllTagsAsFields:   allFields,
		TagKeysAsFields:   include,
		TagDotReplacement: replacement,
		SpanRotation:      indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
		ServiceRotation:   indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
	})
	require.NoError(t, writer.WriteSpans(t.Context(), ToDBModel(sanitizer.Sanitize(td))))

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
		require.Nil(t, body, "one span document")
		body = raw
	}
	require.NotNil(t, body)
	return body
}

func spanWithAttributes(spanAttrs, resourceAttrs, eventAttrs []attr) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	resource := rs.Resource().Attributes()
	resource.PutStr("service.name", "frontend")
	putAttrs(resource, resourceAttrs)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	span.SetSpanID(pcommon.SpanID{1, 2, 3, 4, 5, 6, 7, 8})
	span.SetName("GET /orders")
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Second)))
	putAttrs(span.Attributes(), spanAttrs)
	if len(eventAttrs) > 0 {
		event := span.Events().AppendEmpty()
		event.SetTimestamp(pcommon.NewTimestampFromTime(start))
		putAttrs(event.Attributes(), eventAttrs)
	}
	return td
}

func putAttrs(dest pcommon.Map, attrs []attr) {
	for _, attribute := range attrs {
		dest.PutStr(attribute.key, attribute.value)
	}
}

func readSpanAttributes(t *testing.T, replacement string, body json.RawMessage) map[string]string {
	t.Helper()
	td := readTrace(t, replacement, body)
	require.Equal(t, 1, td.ResourceSpans().Len())
	spans := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 1, spans.Len())
	return stringAttributes(spans.At(0).Attributes())
}

func readResourceAttributes(t *testing.T, replacement string, body json.RawMessage) map[string]string {
	t.Helper()
	td := readTrace(t, replacement, body)
	require.Equal(t, 1, td.ResourceSpans().Len())
	attrs := stringAttributes(td.ResourceSpans().At(0).Resource().Attributes())
	delete(attrs, "service.name")
	return attrs
}

func readEvents(t *testing.T, replacement string, body json.RawMessage) []map[string]string {
	t.Helper()
	td := readTrace(t, replacement, body)
	spans := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 1, spans.Len())
	events := spans.At(0).Events()
	out := make([]map[string]string, events.Len())
	for i := 0; i < events.Len(); i++ {
		out[i] = stringAttributes(events.At(i).Attributes())
	}
	return out
}

func readTrace(t *testing.T, replacement string, body json.RawMessage) ptrace.Traces {
	t.Helper()
	searcher := &captureSearcher{hit: body}
	reader := NewTraceReader(readerParams(searcher, replacement))
	traceID := pcommon.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	var got ptrace.Traces
	reader.GetTraces(t.Context(), tracestore.GetTraceParams{TraceID: traceID})(func(page []ptrace.Traces, err error) bool {
		require.NoError(t, err)
		require.Len(t, page, 1)
		got = page[0]
		return false
	})
	return got
}

func legacyTagQuery(t *testing.T, replacement, key, value string) any {
	t.Helper()
	searcher := &captureSearcher{}
	reader := NewTraceReader(readerParams(searcher, replacement))
	attributes := pcommon.NewMap()
	attributes.PutStr(key, value)
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	reader.FindTraceIDs(t.Context(), tracestore.TraceQueryParams{
		ServiceName:  "frontend",
		Attributes:   attributes,
		StartTimeMin: start,
		StartTimeMax: start.Add(24 * time.Hour),
		SearchDepth:  20,
	})(func(_ tracestore.PageChunk[[]tracestore.FoundTraceID], err error) bool {
		require.NoError(t, err)
		return false
	})
	return searcher.querySource(t)
}

func filterQuery(t *testing.T, replacement string, build func(builder.Predicate) *expression.Call) any {
	t.Helper()
	var predicate builder.Predicate
	searcher := &captureSearcher{}
	reader := NewTraceReader(readerParams(searcher, replacement))
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	reader.FindSpans(t.Context(), tracestore.SpanQueryParams{
		StartTimeMin: start,
		StartTimeMax: start.Add(24 * time.Hour),
		Filter:       build(predicate),
		Pagination:   tracestore.Pagination{PageSize: 10},
	})(func(_ tracestore.PageChunk[ptrace.Traces], err error) bool {
		require.NoError(t, err)
		return false
	})
	return searcher.querySource(t)
}

func readerParams(searcher esclient.Searcher, replacement string) core.SpanReaderParams {
	return core.SpanReaderParams{
		Searcher:          searcher,
		MaxSpanAge:        72 * time.Hour,
		MaxTraceDuration:  24 * time.Hour,
		MaxDocCount:       100,
		TagDotReplacement: replacement,
		Logger:            zap.NewNop(),
		Tracer:            noop.NewTracerProvider().Tracer("tag-dot-alias"),
		SpanRotation:      indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
		ServiceRotation:   indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
	}
}

func objectMap(t *testing.T, body json.RawMessage, path string) map[string]any {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(body, &doc))
	cursor := any(doc)
	for _, step := range strings.Split(path, ".") {
		next, ok := cursor.(map[string]any)
		require.Truef(t, ok, "document has no object at %s", path)
		cursor = next[step]
	}
	object, ok := cursor.(map[string]any)
	require.Truef(t, ok, "%s is not an object: %#v", path, cursor)
	return object
}

func soleObjectKey(t *testing.T, body json.RawMessage, path string) string {
	t.Helper()
	object := objectMap(t, body, path)
	require.Len(t, object, 1)
	var key string
	for found := range object {
		key = found
	}
	return key
}

func elevatedLeaves(t *testing.T, src any, prefixes ...string) []string {
	t.Helper()
	seen := map[string]bool{}
	var leaves []string
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			if field, ok := value["field"].(string); ok {
				if leaf, ok := elevatedLeaf(field, prefixes); ok {
					if !seen[leaf] {
						seen[leaf] = true
						leaves = append(leaves, leaf)
					}
				}
			}
			for field, child := range value {
				if leaf, ok := elevatedLeaf(field, prefixes); ok {
					if !seen[leaf] {
						seen[leaf] = true
						leaves = append(leaves, leaf)
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(src)
	return leaves
}

func elevatedLeaf(field string, prefixes []string) (string, bool) {
	if strings.HasPrefix(field, "tags.") || strings.HasPrefix(field, "process.tags.") || strings.HasPrefix(field, "logs.fields.") {
		return "", false
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(field, prefix) {
			return strings.TrimPrefix(field, prefix), true
		}
	}
	return "", false
}

func nestedKeyValues(t *testing.T, src any) []string {
	t.Helper()
	seen := map[string]bool{}
	var keys []string
	add := func(key string) {
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			for field, child := range value {
				if field == "tags.key" || field == "process.tags.key" || field == "logs.fields.key" {
					switch nested := child.(type) {
					case string:
						add(nested)
					case map[string]any:
						if query, ok := nested["query"].(string); ok {
							add(query)
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(src)
	return keys
}

func stringAttributes(attrs pcommon.Map) map[string]string {
	out := make(map[string]string, attrs.Len())
	attrs.Range(func(key string, value pcommon.Value) bool {
		out[key] = value.AsString()
		return true
	})
	return out
}

type recordingBatchWriter struct {
	items []esclient.BulkItem
}

func (w *recordingBatchWriter) WriteBatch(_ context.Context, items []esclient.BulkItem) error {
	w.items = append(w.items, items...)
	return nil
}

type captureSearcher struct {
	hit   json.RawMessage
	query esquery.Query
}

func (c *captureSearcher) Search(_ context.Context, _ []string, req esclient.SearchRequest) (*esclient.SearchResponse, error) {
	c.query = req.Query
	return &esclient.SearchResponse{}, nil
}

func (c *captureSearcher) MultiSearch(_ context.Context, reqs []esclient.MultiSearchRequest) ([]esclient.SearchResponse, error) {
	out := make([]esclient.SearchResponse, len(reqs))
	for i := range reqs {
		out[i] = esclient.SearchResponse{
			Hits: esclient.HitsResult{
				Total: esclient.TotalHits{Value: 1},
				Hits:  []esclient.SearchHit{{Source: c.hit}},
			},
		}
	}
	return out, nil
}

func (c *captureSearcher) querySource(t *testing.T) any {
	t.Helper()
	require.NotNil(t, c.query)
	source, err := c.query.Source()
	require.NoError(t, err)
	return source
}
