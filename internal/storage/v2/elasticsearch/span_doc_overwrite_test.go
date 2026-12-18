// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	escfg "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

const collisionMarker = "~~COLLIDE~~"

// TestSpanWriteDoesNotReplaceDifferentSpan documents the Elasticsearch span
// write used by the collector. A client that can send spans chooses an
// attribute string so a second span, with the same trace id and span id but a
// different operation and status, is given the same document id as a span
// already stored. Periodic indices (the default) and aliased indices then send
// a bulk "index" action, and that action replaces the stored document. A later
// read of the trace therefore returns the second span.
//
// The witness is derived from the bytes the writer actually marshals. The
// assertion is the outcome: two documents a reader can tell apart must not be
// sent so that one replaces the other. An identical retry may still share a
// document id.
func TestSpanWriteDoesNotReplaceDifferentSpan(t *testing.T) {
	rotation := defaultSpanRotation(t)
	victimTD := spanTraces("submitPayment", ptrace.StatusCodeOk, "paid")
	templateTD := spanTraces("markFailed", ptrace.StatusCodeError, collisionMarker)
	victimBody := spanDocument(t, rotation, victimTD)
	templateBody := spanDocument(t, rotation, templateTD)

	markerAt := bytes.Index(templateBody, []byte(collisionMarker))
	require.NotEqualf(t, -1, markerAt, "writer document did not contain the attacker attribute: %s", templateBody)
	prefix, suffix := templateBody[:markerAt], templateBody[markerAt+len(collisionMarker):]

	witness, err := fnvSecondPreimage(fnv64a(prefix), fnv64a(victimBody), suffix)
	require.NoError(t, err)
	spliced := append(append(append([]byte(nil), prefix...), witness...), suffix...)
	require.Equal(t, fnv64a(victimBody), fnv64a(spliced))

	attackerTD := spanTraces("markFailed", ptrace.StatusCodeError, witness)
	for _, tc := range []struct {
		name       string
		rotation   indices.Rotation
		appendOnly bool
	}{
		{name: "default periodic indices", rotation: defaultSpanRotation(t)},
		{name: "aliased indices", rotation: aliasedSpanRotation()},
		{name: "data stream indices", rotation: dataStreamRotation(), appendOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := writeSpanBatch(t, tc.rotation, victimTD, attackerTD)
			bodies := spanSources(t, items)
			require.Len(t, bodies, 2)

			actions := bulkIndexActions(t, items)
			if tc.appendOnly {
				for _, action := range actions {
					if !isSpanSource(action.source) {
						continue
					}
					require.NotEqual(t, string(es.WriteOpIndex), action.action,
						"data-stream span write used a replacing bulk action")
					require.NotEmpty(t, action.action)
				}
				return
			}

			require.Equal(t, victimBody, bodies[0])
			require.Equal(t, spliced, bodies[1], "writer did not store the attacker attribute verbatim")
			require.Equal(t, fnv64a(bodies[0]), fnv64a(bodies[1]))

			victimName, victimTrace, victimSpan := readStoredSpan(t, bodies[0])
			attackerName, attackerTrace, attackerSpan := readStoredSpan(t, bodies[1])
			require.Equal(t, "submitPayment", victimName)
			require.Equal(t, "markFailed", attackerName)
			require.Equal(t, victimTrace, attackerTrace)
			require.Equal(t, victimSpan, attackerSpan)

			assertNotReplaced(t, actions)
		})
	}
}

func assertNotReplaced(t *testing.T, actions []bulkAction) {
	t.Helper()
	type stored struct {
		action bulkAction
		op     string
	}
	var spans []stored
	for _, action := range actions {
		if !isSpanSource(action.source) {
			continue
		}
		var doc dbmodel.Span
		require.NoError(t, json.Unmarshal(action.source, &doc))
		spans = append(spans, stored{action: action, op: doc.OperationName})
	}
	require.GreaterOrEqual(t, len(spans), 2)
	for i := 0; i < len(spans); i++ {
		for j := i + 1; j < len(spans); j++ {
			a, b := spans[i], spans[j]
			if a.op == b.op && bytes.Equal(a.action.source, b.action.source) {
				continue
			}
			sameDoc := a.action.id != "" && a.action.id == b.action.id && a.action.index == b.action.index
			if sameDoc && replacingBulkAction(a.action.action) && replacingBulkAction(b.action.action) {
				t.Fatalf("spans %q and %q differ, but both were written with bulk action %q to index %q document %q; the later write replaces the stored span and a later read returns only the replacement",
					a.op, b.op, a.action.action, a.action.index, a.action.id)
			}
		}
	}
}

func replacingBulkAction(action string) bool {
	return action == "" || action == string(es.WriteOpIndex)
}

func isSpanSource(source []byte) bool {
	return bytes.Contains(source, []byte(`"traceID"`))
}

func readStoredSpan(t *testing.T, source []byte) (name, traceID, spanID string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(source))
	dec.UseNumber()
	var doc dbmodel.Span
	require.NoError(t, dec.Decode(&doc))
	td, err := tracestore.FromDBModel([]dbmodel.Span{doc})
	require.NoError(t, err)
	spans := td.ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	require.Equal(t, 1, spans.Len())
	return spans.At(0).Name(), spans.At(0).TraceID().String(), spans.At(0).SpanID().String()
}

func spanTraces(operation string, status ptrace.StatusCode, note string) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "billing")
	sp := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	sp.SetTraceID(pcommon.TraceID{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f})
	sp.SetSpanID(pcommon.SpanID{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28})
	start := time.Date(2024, 6, 18, 15, 4, 5, 0, time.UTC)
	sp.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	sp.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	sp.SetName(operation)
	sp.Attributes().PutStr("note", note)
	sp.Status().SetCode(status)
	return td
}

// productionTagKeys mirrors Factory.ensureRequiredFields: the default
// configuration stores span.kind and the error attribute as fields.
func productionTagKeys(t *testing.T) (keys []string, dot string) {
	t.Helper()
	cfg := DefaultConfig()
	tags := cfg.ResolvedTagsAsFields()
	if tags.Include != "" && !strings.HasSuffix(tags.Include, ",") {
		tags.Include += ","
	}
	tags.Include += model.SpanKindKey + ",error"
	if cfg.Tags.HasValue() {
		cfg.Tags = configoptional.Some(tags)
	} else {
		cfg.Indices.Spans.Tags = tags
	}
	var err error
	keys, err = cfg.TagKeysAsFields()
	require.NoError(t, err)
	return keys, tags.DotReplacement
}

func defaultSpanRotation(t *testing.T) indices.Rotation {
	t.Helper()
	cfg := DefaultConfig()
	return indices.BuildRotation("", escfg.SpanIndexName, cfg.ResolvedSpanRotation(), nil, zap.NewNop())
}

func aliasedSpanRotation() indices.Rotation {
	rc := escfg.RotationConfig{
		ManualRollover: configoptional.Some(escfg.ManualRolloverRotation{}),
	}
	return indices.BuildRotation("", escfg.SpanIndexName, rc, nil, zap.NewNop())
}

func dataStreamRotation() indices.Rotation {
	rc := escfg.RotationConfig{
		DataStream: configoptional.Some(escfg.DataStreamRotation{}),
	}
	return indices.BuildRotation("", escfg.SpanIndexName, rc, nil, zap.NewNop())
}

type captureBatch struct {
	items []esclient.BulkItem
}

func (c *captureBatch) WriteBatch(_ context.Context, items []esclient.BulkItem) error {
	c.items = append(c.items, items...)
	return nil
}

func newTraceWriter(t *testing.T, rotation indices.Rotation, batch esclient.BatchWriter) *tracestore.TraceWriter {
	t.Helper()
	keys, dot := productionTagKeys(t)
	cfg := DefaultConfig()
	return tracestore.NewTraceWriter(core.SpanWriterParams{
		BatchWriter:       batch,
		Logger:            zap.NewNop(),
		MetricsFactory:    metrics.NullFactory,
		ServiceOperations: core.NewServiceOperationStorage(nil, zap.NewNop(), time.Hour),
		AllTagsAsFields:   false,
		TagKeysAsFields:   keys,
		TagDotReplacement: dot,
		SpanRotation:      rotation,
		ServiceRotation: indices.BuildRotation(
			"", escfg.ServiceIndexName, cfg.ResolvedServiceRotation(), nil, zap.NewNop(),
		),
	})
}

func spanDocument(t *testing.T, rotation indices.Rotation, td ptrace.Traces) []byte {
	t.Helper()
	bodies := spanSources(t, writeSpanBatch(t, rotation, td))
	require.Len(t, bodies, 1)
	return bodies[0]
}

func writeSpanBatch(t *testing.T, rotation indices.Rotation, batches ...ptrace.Traces) []esclient.BulkItem {
	t.Helper()
	batch := &captureBatch{}
	w := newTraceWriter(t, rotation, batch)
	for _, td := range batches {
		require.NoError(t, w.WriteTraces(context.Background(), td))
	}
	return batch.items
}

func spanSources(t *testing.T, items []esclient.BulkItem) [][]byte {
	t.Helper()
	var bodies [][]byte
	for _, item := range items {
		raw, ok := item.Body.(json.RawMessage)
		if !ok || !isSpanSource(raw) {
			continue
		}
		bodies = append(bodies, append([]byte(nil), raw...))
	}
	return bodies
}

type bulkAction struct {
	action string
	index  string
	id     string
	source []byte
}

func bulkIndexActions(t *testing.T, items []esclient.BulkItem) []bulkAction {
	t.Helper()
	var recorded [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		recorded = append(recorded, body)
		lines := bytes.Split(bytes.TrimRight(body, "\n"), []byte("\n"))
		n := len(lines) / 2
		var b strings.Builder
		b.WriteString(`{"took":1,"errors":false,"items":[`)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"index":{"status":201}}`)
		}
		b.WriteString(`]}`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(server.Close)

	client, err := esclient.NewClient(context.Background(), &escfg.Configuration{
		Servers:         []string{server.URL},
		Version:         uint(es.ElasticV8),
		HTTPCompression: false,
		LogLevel:        "error",
	}, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	indexer, err := esclient.NewBulkIndexer(client, esclient.BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, indexer.WriteBatch(context.Background(), items))
	require.NoError(t, indexer.Close())
	require.NotEmpty(t, recorded)

	var actions []bulkAction
	for _, body := range recorded {
		require.Contains(t, string(body), `"traceID"`, "bulk request was not the plain span documents")
		actions = append(actions, parseBulk(t, body)...)
	}
	return actions
}

func parseBulk(t *testing.T, body []byte) []bulkAction {
	t.Helper()
	lines := bytes.Split(bytes.TrimRight(body, "\n"), []byte("\n"))
	require.Equal(t, 0, len(lines)%2, "bulk body is not action/source pairs")
	var actions []bulkAction
	for i := 0; i < len(lines); i += 2 {
		var meta map[string]map[string]string
		require.NoError(t, json.Unmarshal(lines[i], &meta))
		require.Len(t, meta, 1)
		for action, fields := range meta {
			actions = append(actions, bulkAction{
				action: action,
				index:  fields["_index"],
				id:     fields["_id"],
				source: append([]byte(nil), lines[i+1]...),
			})
		}
	}
	return actions
}
