// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package metricstore

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jptrace/sanitizer"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

// maxOperationSeries is the most distinct (service, operation) series a
// group-by-operation metrics response may contain. maxByOperationRows is the
// most rows the by-operation statements may ask ClickHouse for: one point per
// allowed series across the default one-hour window at the default five-second
// step. A statement with no LIMIT, or a LIMIT above that, is unbounded.
const (
	maxOperationSeries = 100
	maxByOperationRows = maxOperationSeries * int(time.Hour/(5*time.Second))
)

var limitClause = regexp.MustCompile(`(?i)\bLIMIT\s+(\d+)\b`)

func TestGroupByOperationAtCapReturnsEverySeries(t *testing.T) {
	for _, mt := range testCases {
		t.Run(mt.name, func(t *testing.T) {
			names := ingestOperationNames(t, tracestore.NestedLayout{}, maxOperationSeries)
			result, scanned, query, err := queryByOperation(t, mt, names)
			require.NoError(t, err)
			requireBoundedByOperationQuery(t, query)
			require.NotNil(t, result)
			require.Equal(t, maxOperationSeries, operationSeries(result))
			require.Equal(t, maxOperationSeries, scanned)
			requireOnePointPerSeries(t, result)
		})
	}
}

func TestIngestedOperationNamesDoNotUnboundedGroupByMetrics(t *testing.T) {
	const extra = 25
	layouts := []tracestore.AttributeLayout{
		tracestore.NestedLayout{},
		tracestore.MapLayout{},
	}
	for _, layout := range layouts {
		t.Run(layout.Name(), func(t *testing.T) {
			names := ingestOperationNames(t, layout, maxOperationSeries+extra)
			require.Len(t, names, maxOperationSeries+extra)
			for _, mt := range testCases {
				t.Run(mt.name, func(t *testing.T) {
					result, scanned, query, err := queryByOperation(t, mt, names)
					normalized := strings.Join(strings.Fields(query), " ")
					require.Contains(t, normalized, "GROUP BY ts, service_name, name")
					limit := loosestLimit(query)
					limitOK := assert.GreaterOrEqual(t, limit, maxOperationSeries,
						"by-operation statement has no row LIMIT large enough for one point per allowed series")
					limitSizeOK := assert.LessOrEqual(t, limit, maxByOperationRows)
					scanOK := assert.LessOrEqual(t, scanned, maxOperationSeries+1,
						"reader scanned every operation series into memory")
					if !limitOK || !limitSizeOK || !scanOK {
						return
					}
					if err != nil {
						require.LessOrEqual(t, scanned, maxOperationSeries+1,
							"reader scanned every operation series into memory")
						if result != nil {
							require.LessOrEqual(t, operationSeries(result), maxOperationSeries)
							requireOnePointPerSeries(t, result)
						}
						return
					}
					// Reading one past the cap is enough to notice it. Scanning
					// every stored name builds the unbounded map the cap exists
					// to avoid, including when the reader then returns an error.
					require.LessOrEqual(t, scanned, maxOperationSeries+1,
						"reader scanned every operation series into memory")
					require.NotNil(t, result)
					require.Positive(t, operationSeries(result))
					require.LessOrEqual(t, operationSeries(result), maxOperationSeries)
					requireOnePointPerSeries(t, result)
				})
			}
		})
	}
}

// ingestOperationNames writes one span per operation name through the storage
// sanitizer and the ClickHouse writer, and returns the names that were stored
// in the spans.name column. Those names are what the by-operation metrics
// statements group on.
func ingestOperationNames(t *testing.T, layout tracestore.AttributeLayout, n int) []string {
	t.Helper()
	batch := &clickhousetest.Batch{}
	conn := &clickhousetest.Driver{
		BatchResponses: map[string]*clickhousetest.BatchResponse{
			"INSERT INTO spans": {Batch: batch},
		},
	}
	traces := ptrace.NewTraces()
	resource := traces.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr(otelsemconv.ServiceNameKey, "frontend")
	spans := resource.ScopeSpans().AppendEmpty().Spans()
	start := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	want := make([]string, n)
	for i := range n {
		name := fmt.Sprintf("op-%d", i)
		want[i] = name
		span := spans.AppendEmpty()
		span.SetName(name)
		span.SetKind(ptrace.SpanKindServer)
		span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
		span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	}

	err := tracestore.NewWriter(conn, layout).WriteTraces(t.Context(), sanitizer.Sanitize(traces))
	require.NoError(t, err)
	require.Len(t, conn.RecordedQueries, 1)
	nameIdx := columnIndex(conn.RecordedQueries[0], "name")
	require.GreaterOrEqual(t, nameIdx, 0)
	require.Len(t, batch.Appended, n)

	got := make([]string, n)
	for i := range n {
		require.Greater(t, len(batch.Appended[i]), nameIdx)
		stored, ok := batch.Appended[i][nameIdx].(string)
		require.True(t, ok)
		got[i] = stored
	}
	require.Equal(t, want, got)
	return got
}

func queryByOperation(t *testing.T, mt testCase, names []string) (*metrics.MetricFamily, int, string, error) {
	t.Helper()
	rows := make([]metricsRow, len(names))
	ts := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
	for i, name := range names {
		rows[i] = metricsRow{
			Timestamp:   ts,
			ServiceName: "frontend",
			Operation:   name,
			Value:       1,
		}
	}
	var scanned int
	driver := &clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			mt.opQuery: {
				Rows: &clickhousetest.Rows[metricsRow]{
					Data: rows,
					ScanFn: func(dest any, src metricsRow) error {
						scanned++
						return scanMetricsRowWithOpFn(dest, src)
					},
				},
			},
		},
	}
	params := testQueryParams
	params.ServiceNames = []string{"frontend"}
	params.GroupByOperation = true
	params.Lookback = ptr(time.Hour)
	params.Step = ptr(5 * time.Second)
	result, err := mt.queryFn(t, NewReader(driver), params)
	require.NotEmpty(t, driver.RecordedQueries)
	return result, scanned, driver.RecordedQueries[0], err
}

func requireBoundedByOperationQuery(t *testing.T, query string) {
	t.Helper()
	normalized := strings.Join(strings.Fields(query), " ")
	require.Contains(t, normalized, "GROUP BY ts, service_name, name")
	limit := loosestLimit(query)
	require.GreaterOrEqual(t, limit, maxOperationSeries,
		"by-operation statement has no row LIMIT large enough for one point per allowed series")
	require.LessOrEqual(t, limit, maxByOperationRows,
		"by-operation statement LIMIT exceeds one point per allowed series across the default window")
}

func loosestLimit(query string) int {
	loosest := 0
	for _, match := range limitClause.FindAllStringSubmatch(query, -1) {
		n, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		if n > loosest {
			loosest = n
		}
	}
	return loosest
}

func operationSeries(family *metrics.MetricFamily) int {
	seen := make(map[string]struct{}, len(family.GetMetrics()))
	for _, metric := range family.GetMetrics() {
		for _, label := range metric.GetLabels() {
			if label.GetName() == "operation" {
				seen[label.GetValue()] = struct{}{}
			}
		}
	}
	return len(seen)
}

func requireOnePointPerSeries(t *testing.T, family *metrics.MetricFamily) {
	t.Helper()
	for _, metric := range family.GetMetrics() {
		require.Len(t, metric.GetMetricPoints(), 1)
		var operation string
		for _, label := range metric.GetLabels() {
			if label.GetName() == "operation" {
				operation = label.GetValue()
			}
		}
		require.NotEmpty(t, operation)
	}
}

func columnIndex(insertSQL, column string) int {
	start := strings.Index(insertSQL, "(")
	end := strings.Index(insertSQL, ")")
	if start < 0 || end < start {
		return -1
	}
	for i, raw := range strings.Split(insertSQL[start+1:end], ",") {
		if strings.TrimSpace(raw) == column {
			return i
		}
	}
	return -1
}
