// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	dependencystoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// TestHTTPRejectsExpensiveRegexp drives the query HTTP API the way a caller reaches it:
// a GET whose query.filter is a regex the RE2 parser and the portable-pattern check both
// accept. The query service must refuse it before any reader method runs. The same refusal
// covers trace search, trace summaries, and span search, which all finalize through that
// service; gRPC and the MCP tools call the same methods.
func TestHTTPRejectsExpensiveRegexp(t *testing.T) {
	patterns := []string{
		"(a*)*",
		"(?:a*)*",
		"(a*){1000}",
		"(a*){1000,}",
		"(a?){40}",
		strings.Repeat("a", 257),
	}
	routes := []string{routeFindTraces, routeFindSummaries, routeFindSpans}
	for _, pattern := range patterns {
		for _, route := range routes {
			t.Run(route+" "+pattern, func(t *testing.T) {
				reader := &tracestoremocks.Reader{}
				reader.On("SearchCapabilities", mock.Anything).
					Return(elasticsearchCaps(), nil).Maybe()
				reader.On("FindTraces", mock.Anything, mock.Anything).
					Return(emptyTraces()).Maybe()
				reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
					Return(emptySummaries()).Maybe()
				reader.On("FindSpans", mock.Anything, mock.Anything).
					Return(emptySpans()).Maybe()

				gw := &HTTPGateway{
					QueryService: querysvc.NewQueryService(reader, &dependencystoremocks.Reader{}, querysvc.QueryServiceOptions{}),
					Logger:       zap.NewNop(),
					Tracer:       nooptrace.NewTracerProvider(),
				}
				router := http.NewServeMux()
				gw.RegisterRoutes(router)

				q := url.Values{}
				q.Set(paramTimeMin, "2020-01-02T00:00:00Z")
				q.Set(paramTimeMax, "2020-01-02T01:00:00Z")
				q.Set(paramFilter, fmt.Sprintf(
					`{"op":"regex","args":[{"attr":{"key":"http.url"}},{"scalar":{"value":%q}}]}`,
					pattern,
				))
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route+"?"+q.Encode(), http.NoBody))

				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				reader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
				reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
				reader.AssertNotCalled(t, "FindSpans", mock.Anything, mock.Anything)
			})
		}
	}
}

func elasticsearchCaps() tracestore.SearchCapabilities {
	return tracestore.SearchCapabilities{
		WithoutServiceName: true,
		SpanSearch:         true,
		SpanSorting:        true,
		Filter: &tracestore.FilterCapabilities{
			Levels: []expression.Level{
				expression.LevelSpan,
				expression.LevelResource,
				expression.LevelEvent,
			},
			Operators: []expression.Operator{
				expression.OpAnd,
				expression.OpEq,
				expression.OpRegex,
			},
		},
	}
}

func emptyTraces() iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		yield(nil, nil)
	}
}

func emptySummaries() iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
		yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, nil)
	}
}

func emptySpans() iter.Seq2[tracestore.PageChunk[ptrace.Traces], error] {
	return func(yield func(tracestore.PageChunk[ptrace.Traces], error) bool) {
		yield(tracestore.PageChunk[ptrace.Traces]{Results: ptrace.NewTraces()}, nil)
	}
}
