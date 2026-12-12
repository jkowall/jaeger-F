// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package anonymizer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/uimodel"
)

// TestAnonymizeSpan_HashLogsReplacesEveryLogField checks the span that
// AnonymizeSpan returns when HashLogs is set. The returned UI span is what
// the writer encodes into the file meant for sharing, so each log field key
// and value on that span must be the one-way hash of the original text.
// Every log and every field is checked: hashing only the first element still fails.
func TestAnonymizeSpan_HashLogsReplacesEveryLogField(t *testing.T) {
	const (
		key1 = "sqlQuery"
		val1 = "select-secret-row"
		key2 = "error.detail"
		val2 = "connection refused to db"
	)
	span := &model.Span{
		TraceID:       model.NewTraceID(1, 2),
		SpanID:        model.NewSpanID(1),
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
	anonymizer := &Anonymizer{
		mapping: mapping{
			Services:   map[string]string{},
			Operations: map[string]string{},
		},
		options: Options{HashLogs: true},
	}

	got := anonymizer.AnonymizeSpan(span)

	require.Len(t, got.Logs, 2)
	require.Len(t, got.Logs[0].Fields, 1)
	require.Len(t, got.Logs[1].Fields, 2)
	assertLogFieldHashed(t, got.Logs[0].Fields[0], key1, val1)
	assertLogFieldHashed(t, got.Logs[1].Fields[0], key2, val2)
	assertLogFieldHashed(t, got.Logs[1].Fields[1], key1, val1)
}

func assertLogFieldHashed(t *testing.T, field uimodel.KeyValue, key, value string) {
	t.Helper()
	require.Equal(t, hash(key), field.Key)
	require.Equal(t, hash(value), field.Value)
	require.NotEqual(t, key, field.Key)
	require.NotEqual(t, value, field.Value)
}
