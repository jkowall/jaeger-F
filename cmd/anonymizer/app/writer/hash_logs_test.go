// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package writer

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/cmd/anonymizer/app/anonymizer"
	"github.com/jaegertracing/jaeger/cmd/anonymizer/app/uiconv"
	"github.com/jaegertracing/jaeger/internal/uimodel"
)

// hashLogText is the same FNV-64a encoding AnonymizeSpan uses for tag and log text.
func hashLogText(value string) string {
	h := fnv.New64()
	_, _ = h.Write([]byte(value))
	return fmt.Sprintf("%016x", h.Sum64())
}

// TestWriter_HashLogs_SharedFilesOmitCleartextLogFields runs the writer path
// jaeger-anonymizer uses after it has fetched a trace: WriteSpan anonymizes the
// span and appends it to the anonymized file, then the UI extractor reads that
// file and writes the UI trace. With HashLogs set, neither shared file may
// contain the original log key or value, and both must contain the hashes.
func TestWriter_HashLogs_SharedFilesOmitCleartextLogFields(t *testing.T) {
	const (
		key1 = "sqlQuery"
		val1 = "select-secret-row"
		key2 = "error.detail"
		val2 = "connection refused to db"
	)
	traceID := model.NewTraceID(9, 8)
	span := &model.Span{
		TraceID:       traceID,
		SpanID:        model.NewSpanID(3),
		OperationName: "placeOrder",
		Process: &model.Process{
			ServiceName: "checkout",
		},
		Logs: []model.Log{
			{
				Timestamp: time.Unix(1, 0),
				Fields: []model.KeyValue{
					model.String(key1, val1),
				},
			},
			{
				Timestamp: time.Unix(2, 0),
				Fields: []model.KeyValue{
					model.String(key2, val2),
					model.String(key1, val1),
				},
			},
		},
	}

	tempDir := t.TempDir()
	capturedFile := filepath.Join(tempDir, "captured.json")
	anonymizedFile := filepath.Join(tempDir, "anonymized.json")
	mappingFile := filepath.Join(tempDir, "mapping.json")
	uiFile := filepath.Join(tempDir, "anonymized-ui-trace.json")

	w, err := New(Config{
		CapturedFile:   capturedFile,
		AnonymizedFile: anonymizedFile,
		MappingFile:    mappingFile,
		AnonymizerOpts: anonymizer.Options{HashLogs: true},
	}, zap.NewNop())
	require.NoError(t, err)

	require.NoError(t, w.WriteSpan(span))
	w.Close()

	captured, err := os.ReadFile(capturedFile)
	require.NoError(t, err)
	// The captured file is the pre-anonymized copy and must still hold the
	// log text, so a passing anonymized-file check is not an empty write.
	require.Contains(t, string(captured), key1)
	require.Contains(t, string(captured), val1)
	require.Contains(t, string(captured), key2)
	require.Contains(t, string(captured), val2)

	anonymized, err := os.ReadFile(anonymizedFile)
	require.NoError(t, err)
	var shared []uimodel.Span
	require.NoError(t, json.Unmarshal(anonymized, &shared))
	require.Len(t, shared, 1)
	requireHashedLogs(t, shared[0].Logs, key1, val1, key2, val2)
	requireCleartextAbsent(t, string(anonymized), key1, val1, key2, val2)

	require.NoError(t, uiconv.Extract(uiconv.Config{
		CapturedFile: anonymizedFile,
		UIFile:       uiFile,
		TraceID:      traceID.String(),
	}, zap.NewNop()))
	uiData, err := os.ReadFile(uiFile)
	require.NoError(t, err)
	var uiDoc struct {
		Data []uimodel.Trace `json:"data"`
	}
	require.NoError(t, json.Unmarshal(uiData, &uiDoc))
	require.Len(t, uiDoc.Data, 1)
	require.Len(t, uiDoc.Data[0].Spans, 1)
	requireHashedLogs(t, uiDoc.Data[0].Spans[0].Logs, key1, val1, key2, val2)
	requireCleartextAbsent(t, string(uiData), key1, val1, key2, val2)
}

func requireHashedLogs(t *testing.T, logs []uimodel.Log, key1, val1, key2, val2 string) {
	t.Helper()
	require.Len(t, logs, 2)
	require.Len(t, logs[0].Fields, 1)
	require.Len(t, logs[1].Fields, 2)
	requireHashedField(t, logs[0].Fields[0], key1, val1)
	requireHashedField(t, logs[1].Fields[0], key2, val2)
	requireHashedField(t, logs[1].Fields[1], key1, val1)
}

func requireHashedField(t *testing.T, field uimodel.KeyValue, key, value string) {
	t.Helper()
	require.Equal(t, hashLogText(key), field.Key)
	require.Equal(t, hashLogText(value), field.Value)
	require.NotEqual(t, key, field.Key)
	require.NotEqual(t, value, field.Value)
}

func requireCleartextAbsent(t *testing.T, document, key1, val1, key2, val2 string) {
	t.Helper()
	require.NotContains(t, document, key1)
	require.NotContains(t, document, val1)
	require.NotContains(t, document, key2)
	require.NotContains(t, document, val2)
	require.Contains(t, document, hashLogText(key1))
	require.Contains(t, document, hashLogText(val1))
	require.Contains(t, document, hashLogText(key2))
	require.Contains(t, document, hashLogText(val2))
}
