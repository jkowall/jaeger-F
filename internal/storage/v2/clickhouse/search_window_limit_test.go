// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// TestNewFactory_SetsMaxExecutionTime checks the connection clickhouse-go opens.
// Connection settings are copied onto the HTTP query string before the request is sent
// (clickhouse-go v2.51.0 conn_http.go dialHttp). A zero or missing max_execution_time
// leaves the server default, which does not cancel the query.
func TestNewFactory_SetsMaxExecutionTime(t *testing.T) {
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "stop", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	_, err := NewFactory(context.Background(), Configuration{
		Protocol: "http",
		Addresses: []string{
			srv.Listener.Addr().String(),
		},
		DialTimeout: time.Second,
	}, telemetry.NoopSettings())
	require.Error(t, err)
	require.NotEmpty(t, queries)

	raw := queries[0].Get("max_execution_time")
	seconds, convErr := strconv.Atoi(raw)
	require.NoError(t, convErr, "max_execution_time=%q", raw)
	require.Positive(t, seconds)
	require.LessOrEqual(t, seconds, 60)
}
