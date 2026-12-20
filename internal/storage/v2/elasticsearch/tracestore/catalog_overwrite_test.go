// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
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
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/metrics"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// victim and attacker are distinct printable UTF-8 service/operation pairs.
// Under the catalog document id (FNV-64a of the two names, length-prefixed),
// both pairs hash to the same id. A collision-resistant id, or an id that
// contains both names, assigns them different documents.
const (
	victimService   = "sbb0f7c12"
	victimOperation = "57987b64"
	attackerService = "sf2b02a23"
	attackerOp      = "430d81c0"
)

// TestDistinctNamesDoNotOverwriteServiceCatalog is the spec for the service
// catalog document id. A span sender chooses the service name, the operation
// name, and the span start time. Those names are stored as one catalog
// document per index. Two different pairs must not replace each other's
// document, and a write of one pair must not suppress the other pair.
//
// Data-stream service rotation is not covered. Catalog items do not copy
// Rotation.WriteOpType, so they are still sent as index actions, and
// Elasticsearch only accepts create actions on a data stream. That rejects
// the write instead of replacing a document.
func TestDistinctNamesDoNotOverwriteServiceCatalog(t *testing.T) {
	day := time.Date(2024, 6, 18, 15, 4, 5, 0, time.UTC)
	rotations := []struct {
		name    string
		service indices.Rotation
		span    indices.Rotation
		index   string
	}{
		{
			name:    "periodic",
			service: indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
			span:    indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
			index:   "jaeger-service-2024-06-18",
		},
		{
			name:    "aliased",
			service: indices.NewAliasedRotation("jaeger-service-write", "jaeger-service-read"),
			span:    indices.NewAliasedRotation("jaeger-span-write", "jaeger-span-read"),
			index:   "jaeger-service-write",
		},
	}

	for _, rot := range rotations {
		t.Run(rot.name, func(t *testing.T) {
			victimItem := catalogItem(t, rot.service, rot.span, day, victimService, victimOperation, 1)
			attackerItem := catalogItem(t, rot.service, rot.span, day, attackerService, attackerOp, 2)
			require.Equal(t, rot.index, victimItem.Index)
			require.Equal(t, rot.index, attackerItem.Index)
			if victimItem.ID == attackerItem.ID {
				t.Errorf("distinct catalog names share document id %s in index %s", victimItem.ID, victimItem.Index)
			}

			// A second collector, or this one after the service-cache TTL, has not
			// cached the victim hash, so it still sends the colliding document.
			t.Run("other writer replaces victim", func(t *testing.T) {
				first := newCatalogWriter(rot.service, rot.span)
				second := newCatalogWriter(rot.service, rot.span)
				victimBatch := writePair(t, first, day, victimService, victimOperation, 1)
				attackerBatch := writePair(t, second, day, attackerService, attackerOp, 2)
				require.Len(t, victimBatch, 1)
				require.Len(t, attackerBatch, 1)
				assertVictimStored(t, [][]esclient.BulkItem{victimBatch, attackerBatch})
			})

			// The colliding pair is written first and cached. The real names are
			// then offered to that same writer and must still be stored.
			t.Run("cached collision suppresses victim", func(t *testing.T) {
				writer := newCatalogWriter(rot.service, rot.span)
				attackerBatch := writePair(t, writer, day, attackerService, attackerOp, 1)
				victimBatch := writePair(t, writer, day, victimService, victimOperation, 2)
				require.Len(t, attackerBatch, 1)
				assertVictimStored(t, [][]esclient.BulkItem{attackerBatch, victimBatch})
			})
		})
	}
}

type catalogWriter struct {
	traces  *TraceWriter
	capture *captureWriter
}

func newCatalogWriter(serviceRot, spanRot indices.Rotation) *catalogWriter {
	capture := &captureWriter{}
	return &catalogWriter{
		capture: capture,
		traces: NewTraceWriter(core.SpanWriterParams{
			BatchWriter:       capture,
			Logger:            zap.NewNop(),
			MetricsFactory:    metrics.NullFactory,
			ServiceOperations: core.NewServiceOperationStorage(nil, zap.NewNop(), 0),
			SpanRotation:      spanRot,
			ServiceRotation:   serviceRot,
		}),
	}
}

// catalogItem writes one sanitized span through TraceWriter and returns the
// catalog bulk item the writer emitted for it.
func catalogItem(t *testing.T, serviceRot, spanRot indices.Rotation, start time.Time, service, operation string, n byte) esclient.BulkItem {
	t.Helper()
	items := writePair(t, newCatalogWriter(serviceRot, spanRot), start, service, operation, n)
	require.Len(t, items, 1)
	return items[0]
}

// writePair sends one span through the storage exporter's sanitizer and then
// TraceWriter. The returned items are the catalog documents that call emitted.
func writePair(t *testing.T, writer *catalogWriter, start time.Time, service, operation string, n byte) []esclient.BulkItem {
	t.Helper()
	td := sanitizer.Sanitize(spanTraces(t, service, operation, start, n))
	gotService, gotOperation := spanNames(t, td)
	require.Equal(t, service, gotService)
	require.Equal(t, operation, gotOperation)
	require.NoError(t, writer.traces.WriteTraces(context.Background(), td))
	return catalogBulkItems(writer.capture.take())
}

func assertVictimStored(t *testing.T, batches [][]esclient.BulkItem) {
	t.Helper()
	for _, encode := range []struct {
		name string
		fn   func(*testing.T, []esclient.BulkItem) []byte
	}{
		{"sync", encodeSyncBulk},
		{"async", encodeAsyncBulk},
	} {
		t.Run(encode.name, func(t *testing.T) {
			store := newCatalogStore()
			var last []byte
			for _, batch := range batches {
				if len(batch) == 0 {
					continue
				}
				last = encode.fn(t, batch)
				require.NoError(t, store.apply(last))
			}
			if !store.has(victimService, victimOperation) {
				t.Errorf("catalog no longer contains %s/%s after the other pair was written; stored %s; bulk %s",
					victimService, victimOperation, store, last)
			}
		})
	}
}

func catalogBulkItems(items []esclient.BulkItem) []esclient.BulkItem {
	var catalog []esclient.BulkItem
	for _, item := range items {
		if _, ok := item.Body.(dbmodel.Service); ok {
			catalog = append(catalog, item)
		}
	}
	return catalog
}

type captureWriter struct {
	items []esclient.BulkItem
}

func (c *captureWriter) WriteBatch(_ context.Context, items []esclient.BulkItem) error {
	c.items = append(c.items, items...)
	return nil
}

func (c *captureWriter) take() []esclient.BulkItem {
	out := c.items
	c.items = nil
	return out
}

func spanTraces(t *testing.T, service, operation string, start time.Time, n byte) ptrace.Traces {
	t.Helper()
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, service)
	span := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(operation)
	span.SetTraceID(traceID(t, n))
	span.SetSpanID(spanID(t, n))
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	return td
}

func spanNames(t *testing.T, td ptrace.Traces) (string, string) {
	t.Helper()
	rs := td.ResourceSpans().At(0)
	value, ok := rs.Resource().Attributes().Get(otelsemconv.ServiceNameKey)
	require.True(t, ok)
	span := rs.ScopeSpans().At(0).Spans().At(0)
	return value.AsString(), span.Name()
}

func traceID(t *testing.T, n byte) pcommon.TraceID {
	t.Helper()
	raw, err := hex.DecodeString("00000000000000000000000000000001")
	require.NoError(t, err)
	raw[15] = n
	var id pcommon.TraceID
	copy(id[:], raw)
	return id
}

func spanID(t *testing.T, n byte) pcommon.SpanID {
	t.Helper()
	raw, err := hex.DecodeString("0000000000000001")
	require.NoError(t, err)
	raw[7] = n
	var id pcommon.SpanID
	copy(id[:], raw)
	return id
}

// catalogStore applies bulk NDJSON with the Elasticsearch 9.5.3 index and
// create semantics. An index action with no if_seq_no/if_primary_term uses
// OpType.INDEX, whose version stays MATCH_ANY, so an existing id is replaced.
// A create action uses MATCH_DELETED and leaves an existing document in place.
type catalogStore struct {
	docs map[string]map[string]string
}

func newCatalogStore() *catalogStore {
	return &catalogStore{docs: map[string]map[string]string{}}
}

func (s *catalogStore) has(service, operation string) bool {
	for _, src := range s.docs {
		if src["serviceName"] == service && src["operationName"] == operation {
			return true
		}
	}
	return false
}

func (s *catalogStore) String() string {
	parts := make([]string, 0, len(s.docs))
	for id, src := range s.docs {
		parts = append(parts, fmt.Sprintf("%s=%s/%s", id, src["serviceName"], src["operationName"]))
	}
	return fmt.Sprint(parts)
}

func (s *catalogStore) apply(ndjson []byte) error {
	lines := nonEmptyLines(ndjson)
	if len(lines)%2 != 0 {
		return fmt.Errorf("bulk body has %d non-empty lines", len(lines))
	}
	for i := 0; i < len(lines); i += 2 {
		var meta map[string]struct {
			Index string `json:"_index"`
			ID    string `json:"_id"`
		}
		if err := json.Unmarshal(lines[i], &meta); err != nil {
			return fmt.Errorf("bulk action: %w", err)
		}
		if len(meta) != 1 {
			return fmt.Errorf("bulk action has %d operations", len(meta))
		}
		var src map[string]string
		if err := json.Unmarshal(lines[i+1], &src); err != nil {
			return fmt.Errorf("bulk source: %w", err)
		}
		for action, loc := range meta {
			key := loc.Index + "\x00" + loc.ID
			switch action {
			case string(es.WriteOpIndex):
				s.docs[key] = src
			case string(es.WriteOpCreate):
				if _, exists := s.docs[key]; !exists {
					s.docs[key] = src
				}
			default:
				return fmt.Errorf("unexpected bulk action %q", action)
			}
		}
	}
	return nil
}

func nonEmptyLines(body []byte) [][]byte {
	var lines [][]byte
	for _, line := range bytes.Split(body, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			lines = append(lines, line)
		}
	}
	return lines
}

func encodeSyncBulk(t *testing.T, items []esclient.BulkItem) []byte {
	t.Helper()
	return postBulk(t, func(client *esclient.Client) {
		writer := esclient.NewSyncBulkWriter(client, 0, false, metrics.NullFactory, zap.NewNop())
		require.NoError(t, writer.WriteBatch(context.Background(), items))
	})
}

func encodeAsyncBulk(t *testing.T, items []esclient.BulkItem) []byte {
	t.Helper()
	return postBulk(t, func(client *esclient.Client) {
		indexer, err := esclient.NewBulkIndexer(client, esclient.BulkIndexerConfig{}, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		require.NoError(t, indexer.WriteBatch(context.Background(), items))
		require.NoError(t, indexer.Close())
	})
}

func postBulk(t *testing.T, write func(*esclient.Client)) []byte {
	t.Helper()
	var mu sync.Mutex
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		mu.Lock()
		body = append(body, payload...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bulkAccepted(len(nonEmptyLines(payload)) / 2))
	}))
	t.Cleanup(server.Close)

	client, err := esclient.NewClient(context.Background(), &config.Configuration{
		Servers: []string{server.URL},
		Version: uint(es.ElasticV9),
	}, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	write(client)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, body)
	return append([]byte(nil), body...)
}

func bulkAccepted(n int) []byte {
	items := make([]map[string]map[string]int, n)
	for i := range items {
		items[i] = map[string]map[string]int{"index": {"status": http.StatusCreated}}
	}
	encoded, err := json.Marshal(map[string]any{"errors": false, "items": items})
	if err != nil {
		panic(err)
	}
	return encoded
}
