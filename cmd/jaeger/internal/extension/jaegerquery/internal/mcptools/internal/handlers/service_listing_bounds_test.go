// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"fmt"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/clickhousetest"
	chtracestore "github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// Same cap as internal/storage/v2/clickhouse/tracestore/service_listing_bounds_test.go.
// The tool trims its reply to 100 names, but it still asks the reader for every name first.
const maxListedRows = 10000

func TestMCPGetServicesDoesNotLoadUnboundedNames(t *testing.T) {
	rows := newMCPListingRows(maxListedRows + 1)
	reader := chtracestore.NewReader(&clickhousetest.Driver{
		QueryResponses: map[string]*clickhousetest.QueryResponse{
			"FROM services": {Rows: rows},
		},
	}, chtracestore.NestedLayout{}, chtracestore.ReaderConfig{})
	queryService := querysvc.NewQueryService(reader, &mocks.Reader{}, querysvc.QueryServiceOptions{})
	handler := &getServicesHandler{queryService: queryService}

	_, output, err := handler.handle(context.Background(), &mcp.CallToolRequest{}, types.GetServicesInput{})
	require.LessOrEqual(t, rows.scans, maxListedRows)
	if err == nil {
		require.LessOrEqual(t, len(output.Services), maxListedRows)
	}
}

type mcpListingRows struct {
	driver.Rows
	names []string
	index int
	scans int
}

func newMCPListingRows(n int) *mcpListingRows {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("service-%d", i)
	}
	return &mcpListingRows{names: names}
}

func (r *mcpListingRows) Next() bool {
	if r.index >= len(r.names) {
		return false
	}
	r.index++
	return true
}

func (r *mcpListingRows) ScanStruct(dest any) error {
	r.scans++
	switch row := dest.(type) {
	case *dbmodel.Service:
		row.Name = r.names[r.index-1]
	default:
		return fmt.Errorf("unexpected scan dest %T", dest)
	}
	return nil
}

func (r *mcpListingRows) Err() error { return nil }

func (*mcpListingRows) Close() error { return nil }

func (r *mcpListingRows) Reset() { r.index = 0 }
