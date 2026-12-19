// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	dependencystoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

func windowGateway(t *testing.T) (*testGateway, *HTTPGateway) {
	t.Helper()
	gw := &testGateway{reader: &tracestoremocks.Reader{}}
	gw.reader.Test(t)
	gw.reader.On("SearchCapabilities", mock.Anything).Return(tracestore.SearchCapabilities{
		WithoutServiceName: true,
		SpanSearch:         true,
		SpanSorting:        true,
	}, nil).Maybe()
	gw.reader.On("FindSpans", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[ptrace.Traces], error](func(func(tracestore.PageChunk[ptrace.Traces], error) bool) {})).Maybe()
	gw.reader.On("FindTraces", mock.Anything, mock.Anything).
		Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()
	gw.reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {})).Maybe()

	hgw := &HTTPGateway{
		QueryService: querysvc.NewQueryService(gw.reader, &dependencystoremocks.Reader{}, querysvc.QueryServiceOptions{}),
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	gw.router = http.NewServeMux()
	hgw.RegisterRoutes(gw.router)
	return gw, hgw
}

func attackWindowQuery() url.Values {
	q := url.Values{}
	q.Set("query.startTimeMin", time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano))
	return q
}

func TestHTTPGateway_RejectsUnboundedSearchWindow(t *testing.T) {
	const durationOrder = `[{"expression":{"field":{"level":"span","name":"duration"}},"direction":"desc"}]`

	tests := []struct {
		name string
		path string
	}{
		{name: "span search ordered by duration", path: "/api/v3/spans"},
		{name: "trace search with a selective duration filter", path: "/api/v3/traces"},
		{name: "trace summaries with a selective duration filter", path: "/api/v3/trace-summaries"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw, _ := windowGateway(t)
			q := attackWindowQuery()
			if tt.path == "/api/v3/spans" {
				q.Set("query.pagination.pageSize", "1")
				q.Set("query.orderBy", durationOrder)
			} else {
				q.Set("query.serviceName", "frontend")
				q.Set("query.durationMin", "1000h")
			}
			w := httptest.NewRecorder()
			gw.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path+"?"+q.Encode(), http.NoBody))
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "window")
			assert.Empty(t, gw.reader.Calls)
		})
	}
}

func TestHTTPGateway_AllowsBoundedSpanSearch(t *testing.T) {
	gw, _ := windowGateway(t)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	q := url.Values{}
	q.Set("query.startTimeMin", start.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", start.Add(time.Hour).Format(time.RFC3339Nano))
	q.Set("query.pagination.pageSize", "1")
	q.Set("query.orderBy", `[{"expression":{"field":{"level":"span","name":"duration"}},"direction":"desc"}]`)

	w := httptest.NewRecorder()
	gw.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/spans?"+q.Encode(), http.NoBody))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var saw bool
	for _, call := range gw.reader.Calls {
		if call.Method == "FindSpans" {
			saw = true
		}
	}
	require.True(t, saw, "a one hour duration sort is still executed")
}

func TestGRPC_RejectsUnboundedSearchWindow(t *testing.T) {
	gw, hgw := windowGateway(t)
	handler := &Handler{QueryService: hgw.QueryService}
	start := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	encoded, err := expressionproto.ToProto(tracestore.OrderBySpanField("duration", tracestore.SortDescending).Expression)
	require.NoError(t, err)

	err = handler.FindSpans(&api_v3.FindSpansRequest{Query: &api_v3.SpanQueryParameters{
		StartTimeMin: start,
		StartTimeMax: end,
		OrderBy:      []*api_v3.SpanSortOrder{{Expression: encoded, Direction: "desc"}},
		Pagination:   &api_v3.Pagination{PageSize: 1},
	}}, &fakeStream[api_v3.FindSpansResponse]{})
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
	assert.Contains(t, status.Convert(err).Message(), "window")

	err = handler.internalFindTraces(t.Context(), &api_v3.FindTracesRequest{Query: &api_v3.TraceQueryParameters{
		ServiceName:  "frontend",
		StartTimeMin: start,
		StartTimeMax: end,
		DurationMin:  1000 * time.Hour,
	}}, func(*jptrace.TracesData) error { return nil })
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
	assert.Empty(t, gw.reader.Calls)
}
