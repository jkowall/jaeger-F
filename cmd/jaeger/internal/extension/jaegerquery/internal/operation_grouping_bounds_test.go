// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/config/promcfg"
	"github.com/jaegertracing/jaeger/internal/proto-gen/api_v2/metrics"
	promfactory "github.com/jaegertracing/jaeger/internal/storage/metricstore/prometheus"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/metricstore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// attackerOperations is larger than a breakdown a query process can safely copy.
// The assertion is "fewer than every attacker-chosen operation", not a specific cap.
const attackerOperations = 4000

// cardinalityCount and cardinalityRatio match the PromQL aggregations that bound
// how many series a range query returns. topk, bottomk, and limitk keep at most
// k series. limit_ratio keeps about |ratio| of the input series.
var (
	cardinalityCount = regexp.MustCompile(`(?:topk|bottomk|limitk)\(\s*([0-9]+)\s*,`)
	cardinalityRatio = regexp.MustCompile(`limit_ratio\(\s*([+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+))\s*,`)
	groupByClause    = regexp.MustCompile(`by\s*\(([^)]*)\)`)
)

// operationSeriesBackend is a Prometheus /api/v1/query_range stand-in. It applies
// the cardinality of the PromQL aggregations above. A query that groups by
// span_name and has none of those aggregations returns one series for every
// attacker-chosen operation. A query that does not group by operation returns
// a single service series.
type operationSeriesBackend struct {
	operations int
	fullSize   int
	url        string

	mu      sync.Mutex
	written int
	queries []string
}

func newOperationSeriesBackend(t *testing.T, operations int) *operationSeriesBackend {
	t.Helper()
	b := &operationSeriesBackend{operations: operations}
	b.fullSize = len(operationMatrix(operations))
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

func (b *operationSeriesBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	query := r.Form.Get("query")
	body := operationMatrix(b.seriesForQuery(query))

	b.mu.Lock()
	b.written += len(body)
	b.queries = append(b.queries, query)
	b.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(body); err != nil {
		return
	}
}

func (b *operationSeriesBackend) seriesForQuery(query string) int {
	if !queryGroupsByOperation(query) {
		return 1
	}
	n := b.operations
	capped := false
	for _, match := range cardinalityCount.FindAllStringSubmatch(query, -1) {
		k, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		capped = true
		if k < n {
			n = k
		}
	}
	for _, match := range cardinalityRatio.FindAllStringSubmatch(query, -1) {
		ratio, err := strconv.ParseFloat(match[1], 64)
		if err != nil || math.IsNaN(ratio) {
			continue
		}
		capped = true
		k := int(math.Ceil(math.Abs(ratio) * float64(b.operations)))
		if k < n {
			n = k
		}
	}
	if !capped {
		return b.operations
	}
	return n
}

func queryGroupsByOperation(query string) bool {
	clauses := groupByClause.FindAllStringSubmatch(query, -1)
	if len(clauses) == 0 {
		return strings.Contains(query, "span_name")
	}
	for _, clause := range clauses {
		for _, label := range strings.Split(clause[1], ",") {
			if strings.TrimSpace(label) == "span_name" {
				return true
			}
		}
	}
	return false
}

func operationMatrix(series int) []byte {
	var buf strings.Builder
	buf.Grow(series*96 + 64)
	buf.WriteString(`{"status":"success","data":{"resultType":"matrix","result":[`)
	for i := range series {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"metric":{"service_name":"frontend","span_name":"op-%d"},"values":[[1700000000,"1"],[1700000005,"1"],[1700000010,"1"],[1700000015,"1"]]}`, i)
	}
	buf.WriteString(`]}}`)
	return []byte(buf.String())
}

func (b *operationSeriesBackend) bytesWritten() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.written
}

func (b *operationSeriesBackend) queryList() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.queries))
	copy(out, b.queries)
	return out
}

func TestUnauthenticatedOperationGroupingDoesNotCopyEverySeries(t *testing.T) {
	// No Authorization header: the metrics routes do not require one.
	cases := []struct {
		name string
		path string
	}{
		{
			name: "calls",
			path: "/api/metrics/calls?service=frontend&groupByOperation=true",
		},
		{
			name: "errors",
			path: "/api/metrics/errors?service=frontend&groupByOperation=true",
		},
		{
			name: "latencies",
			path: "/api/metrics/latencies?service=frontend&quantile=0.95&groupByOperation=true",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newOperationSeriesBackend(t, attackerOperations)
			reader := prometheusMetricsReader(t, backend.url)
			api := initializeTestServer(t, HandlerOptions.MetricsQueryService(reader))

			req, err := http.NewRequest(http.MethodGet, api.server.URL+tc.path, http.NoBody)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			respBody, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			written := backend.bytesWritten()
			require.Lessf(t, written, backend.fullSize,
				"groupByOperation pulled %d bytes from the metrics backend; the payload of every attacker-chosen operation is %d bytes; queries %q; http %d",
				written, backend.fullSize, backend.queryList(), resp.StatusCode)

			if resp.StatusCode == http.StatusOK {
				var family metrics.MetricFamily
				require.NoError(t, jsonpb.UnmarshalString(string(respBody), &family))
				require.Lessf(t, len(family.Metrics), attackerOperations,
					"response copied %d metrics for %d attacker-chosen operations",
					len(family.Metrics), attackerOperations)
			}
		})
	}
}

func prometheusMetricsReader(t *testing.T, serverURL string) metricstore.Reader {
	t.Helper()
	telset := telemetry.NoopSettings()
	factory, err := promfactory.NewFactoryWithConfig(promcfg.Configuration{
		ServerURL:         serverURL,
		ConnectTimeout:    0,
		NormalizeCalls:    true,
		NormalizeDuration: true,
		LatencyUnit:       "ms",
	}, telset, nil)
	require.NoError(t, err)
	reader, err := factory.CreateMetricsReader()
	require.NoError(t, err)
	return reader
}
