// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	chmetricstore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/metricstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/sql"
)

// These match the caps in the ClickHouse metricstore cardinality tests.
// The default metrics window is one hour and the default step is five seconds.
const (
	maxOperationSeries = 100
	maxByOperationRows = maxOperationSeries * int(time.Hour/(5*time.Second))
)

var limitClause = regexp.MustCompile(`(?i)\bLIMIT\s+(\d+)\b`)

type operationMetricRow struct {
	Timestamp   time.Time
	ServiceName string
	Operation   string
	Value       float64
}

func TestMetricsAPIGroupByOperationIsBounded(t *testing.T) {
	const extra = 25
	cases := []struct {
		name    string
		path    string
		opQuery string
	}{
		{
			name:    "calls",
			path:    "/api/metrics/calls?service=frontend&groupByOperation=true",
			opQuery: sql.SelectCallRatesByOperation,
		},
		{
			name:    "errors",
			path:    "/api/metrics/errors?service=frontend&groupByOperation=true",
			opQuery: sql.SelectErrorRatesByOperation,
		},
		{
			name:    "latencies",
			path:    "/api/metrics/latencies?service=frontend&groupByOperation=true&quantile=0.95",
			opQuery: sql.SelectLatenciesByOperation,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := maxOperationSeries + extra
			rows := make([]operationMetricRow, n)
			ts := time.Date(2025, 1, 1, 11, 30, 0, 0, time.UTC)
			for i := range n {
				rows[i] = operationMetricRow{
					Timestamp:   ts,
					ServiceName: "frontend",
					Operation:   fmt.Sprintf("op-%d", i),
					Value:       1,
				}
			}
			var scanned int
			driver := &clickhousetest.Driver{
				QueryResponses: map[string]*clickhousetest.QueryResponse{
					tc.opQuery: {
						Rows: &clickhousetest.Rows[operationMetricRow]{
							Data: rows,
							ScanFn: func(dest any, src operationMetricRow) error {
								scanned++
								fields := dest.([]any)
								*fields[0].(*time.Time) = src.Timestamp
								*fields[1].(*string) = src.ServiceName
								*fields[2].(*string) = src.Operation
								*fields[3].(*float64) = src.Value
								return nil
							},
						},
					},
				},
			}
			server := initializeTestServer(t, HandlerOptions.MetricsQueryService(chmetricstore.NewReader(driver)))

			resp, err := http.Get(server.server.URL + tc.path)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			require.NotEmpty(t, driver.RecordedQueries)
			require.NotEmpty(t, driver.RecordedArgs)
			assertDefaultMetricsWindow(t, driver.RecordedArgs[0])
			normalized := strings.Join(strings.Fields(driver.RecordedQueries[0]), " ")
			require.Contains(t, normalized, "GROUP BY ts, service_name, name")
			limit := loosestLimit(driver.RecordedQueries[0])
			limitOK := assert.GreaterOrEqual(t, limit, maxOperationSeries,
				"by-operation statement has no row LIMIT large enough for one point per allowed series")
			limitSizeOK := assert.LessOrEqual(t, limit, maxByOperationRows)
			scanOK := assert.LessOrEqual(t, scanned, maxOperationSeries+1,
				"metrics API kept every operation series from the default window")
			if resp.StatusCode == http.StatusOK {
				var family metrics.MetricFamily
				require.NoError(t, new(jsonpb.Unmarshaler).Unmarshal(strings.NewReader(string(body)), &family))
				withinCap := assert.LessOrEqual(t, operationSeries(&family), maxOperationSeries,
					"metrics response contained every operation series")
				if limitOK && limitSizeOK && scanOK && withinCap {
					for _, metric := range family.GetMetrics() {
						require.Len(t, metric.GetMetricPoints(), 1)
					}
				}
			} else {
				assert.GreaterOrEqual(t, resp.StatusCode, 400)
				assert.NotContains(t, string(body), fmt.Sprintf("op-%d", n-1))
			}
		})
	}
}

func assertDefaultMetricsWindow(t *testing.T, args []any) {
	t.Helper()
	require.NotEmpty(t, args)
	step, ok := args[0].(uint64)
	require.True(t, ok)
	require.Equal(t, uint64(5), step)

	var window []time.Time
	for _, arg := range args {
		if ts, isTime := arg.(time.Time); isTime {
			window = append(window, ts)
		}
	}
	require.Len(t, window, 2)
	require.Equal(t, time.Hour, window[1].Sub(window[0]))
	require.Contains(t, args, []string{"frontend"})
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
