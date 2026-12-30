// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/proto-gen/api_v2"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// Same cap as internal/storage/v2/clickhouse/tracestore/service_listing_bounds_test.go.
const maxListedRows = 10000

func TestGRPCV2GetServicesDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newV2ListingRows(maxListedRows + 1)
	handler := NewGRPCHandler(v2ListingQueryService(map[string]*clickhousetest.QueryResponse{
		"FROM services": {Rows: rows},
	}), GRPCHandlerOptions{Logger: zap.NewNop()})
	response, err := handler.GetServices(context.Background(), &api_v2.GetServicesRequest{})
	require.LessOrEqual(t, rows.scans, maxListedRows)
	if err == nil {
		require.LessOrEqual(t, len(response.GetServices()), maxListedRows)
	}
}

func TestGRPCV2GetOperationsDoesNotReturnUnboundedNames(t *testing.T) {
	rows := newV2ListingRows(maxListedRows + 1)
	handler := NewGRPCHandler(v2ListingQueryService(map[string]*clickhousetest.QueryResponse{
		"FROM operations": {Rows: rows},
	}), GRPCHandlerOptions{Logger: zap.NewNop()})
	response, err := handler.GetOperations(context.Background(), &api_v2.GetOperationsRequest{
		Service: "frontend",
	})
	require.LessOrEqual(t, rows.scans, maxListedRows)
	if err == nil {
		require.LessOrEqual(t, len(response.GetOperations()), maxListedRows)
		require.LessOrEqual(t, len(response.GetOperationNames()), maxListedRows)
	}
}

func v2ListingQueryService(responses map[string]*clickhousetest.QueryResponse) *querysvc.QueryService {
	reader := chtracestore.NewReader(&clickhousetest.Driver{QueryResponses: responses}, chtracestore.NestedLayout{}, chtracestore.ReaderConfig{})
	return querysvc.NewQueryService(reader, &mocks.Reader{}, querysvc.QueryServiceOptions{})
}

type v2ListingRows struct {
	driver.Rows
	names []string
	index int
	scans int
}

func newV2ListingRows(n int) *v2ListingRows {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("service-%d", i)
	}
	return &v2ListingRows{names: names}
}

func (r *v2ListingRows) Next() bool {
	if r.index >= len(r.names) {
		return false
	}
	r.index++
	return true
}

func (r *v2ListingRows) ScanStruct(dest any) error {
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

func (r *v2ListingRows) Err() error { return nil }

func (*v2ListingRows) Close() error { return nil }

func (r *v2ListingRows) Reset() { r.index = 0 }
