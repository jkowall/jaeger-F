// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/require"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// Same cap as internal/storage/v2/clickhouse/tracestore/service_listing_bounds_test.go.
const maxListedRows = 10000

func TestHTTPGetServicesDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newListingRows(maxListedRows + 1)
	gateway := listingGateway(t, map[string]*clickhousetest.QueryResponse{
		"FROM services": {Rows: rows},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v3/services", http.NoBody)
	gateway.ServeHTTP(rec, req)

	require.LessOrEqual(t, rows.scans, maxListedRows)
	if rec.Code == http.StatusOK {
		var response api_v3.GetServicesResponse
		require.NoError(t, jsonpb.Unmarshal(rec.Body, &response))
		require.LessOrEqual(t, len(response.Services), maxListedRows)
	}
}

func TestHTTPGetOperationsDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newListingRows(maxListedRows + 1)
	gateway := listingGateway(t, map[string]*clickhousetest.QueryResponse{
		"FROM operations": {Rows: rows},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v3/operations?service=frontend", http.NoBody)
	gateway.ServeHTTP(rec, req)

	require.LessOrEqual(t, rows.scans, maxListedRows)
	if rec.Code == http.StatusOK {
		var response api_v3.GetOperationsResponse
		require.NoError(t, jsonpb.Unmarshal(rec.Body, &response))
		require.LessOrEqual(t, len(response.Operations), maxListedRows)
	}
}

func TestGRPCGetServicesDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newListingRows(maxListedRows + 1)
	handler := &Handler{QueryService: listingQueryService(map[string]*clickhousetest.QueryResponse{
		"FROM services": {Rows: rows},
	})}
	response, err := handler.GetServices(context.Background(), &api_v3.GetServicesRequest{})
	require.LessOrEqual(t, rows.scans, maxListedRows)
	if err == nil {
		require.LessOrEqual(t, len(response.GetServices()), maxListedRows)
	}
}

func TestGRPCGetOperationsDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newListingRows(maxListedRows + 1)
	handler := &Handler{QueryService: listingQueryService(map[string]*clickhousetest.QueryResponse{
		"span_kind = ?": {Rows: rows},
	})}
	response, err := handler.GetOperations(context.Background(), &api_v3.GetOperationsRequest{
		Service:  "frontend",
		SpanKind: "server",
	})
	require.LessOrEqual(t, rows.scans, maxListedRows)
	if err == nil {
		require.LessOrEqual(t, len(response.GetOperations()), maxListedRows)
	}
}

func listingGateway(t *testing.T, responses map[string]*clickhousetest.QueryResponse) *http.ServeMux {
	t.Helper()
	gateway := &HTTPGateway{
		QueryService: listingQueryService(responses),
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gateway.RegisterRoutes(mux)
	return mux
}

func listingQueryService(responses map[string]*clickhousetest.QueryResponse) *querysvc.QueryService {
	reader := chtracestore.NewReader(&clickhousetest.Driver{QueryResponses: responses}, chtracestore.NestedLayout{}, chtracestore.ReaderConfig{})
	return querysvc.NewQueryService(reader, &mocks.Reader{}, querysvc.QueryServiceOptions{})
}

type listingRows struct {
	driver.Rows
	names []string
	index int
	scans int
}

func newListingRows(n int) *listingRows {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("service-%d", i)
	}
	return &listingRows{names: names}
}

func (r *listingRows) Next() bool {
	if r.index >= len(r.names) {
		return false
	}
	r.index++
	return true
}

func (r *listingRows) ScanStruct(dest any) error {
	r.scans++
	switch row := dest.(type) {
	case *dbmodel.Service:
		row.Name = r.names[r.index-1]
	case *dbmodel.Operation:
		row.Name = r.names[r.index-1]
		row.SpanKind = "server"
	default:
		return fmt.Errorf("unexpected scan dest %T", dest)
	}
	return nil
}

func (r *listingRows) Err() error { return nil }

func (*listingRows) Close() error { return nil }

// Satisfy clickhousetest.TestRows so the driver can reset the cursor.
func (r *listingRows) Reset() { r.index = 0 }
