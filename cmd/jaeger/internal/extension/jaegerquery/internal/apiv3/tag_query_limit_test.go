// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ast "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	expressionproto "github.com/jaegertracing/jaeger/internal/proto/expression/v1"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
)

// maxTagPredicates is the most tag predicates a trace search may carry, whether
// they arrive as query.attributes or as attribute equalities inside a filter
// that a backend without filter support rewrites into attributes. The query
// service refuses a larger set before the storage reader is called. Cassandra
// turns each predicate into its own index read, and search depth may be
// MaxSearchDepth, so an uncapped map is one request that fans out into
// thousands of reads.
const maxTagPredicates = 32

type storageSpy struct {
	reader *tracestoremocks.Reader
	calls  int
	attrs  int
	depth  uint32
}

func newStorageSpy() *storageSpy {
	spy := &storageSpy{reader: &tracestoremocks.Reader{}}
	spy.reader.On("SearchCapabilities", mock.Anything).
		Return(tracestore.SearchCapabilities{}, nil).Maybe()
	spy.reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return(iter.Seq2[tracestore.PageChunk[[]tracestore.TraceSummary], error](func(yield func(tracestore.PageChunk[[]tracestore.TraceSummary], error) bool) {
			yield(tracestore.PageChunk[[]tracestore.TraceSummary]{}, fmt.Errorf("unsupported: %w", errors.ErrUnsupported))
		})).Maybe()
	spy.reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		query := args.Get(1).(tracestore.TraceQueryParams)
		spy.calls++
		spy.attrs = query.Attributes.Len()
		spy.depth = query.SearchDepth
	}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()
	return spy
}

func (s *storageSpy) queryService() *querysvc.QueryService {
	return querysvc.NewQueryService(s.reader, &depstoremocks.Reader{}, querysvc.QueryServiceOptions{})
}

func (s *storageSpy) httpHandler() http.Handler {
	gw := &HTTPGateway{
		QueryService: s.queryService(),
		Logger:       zap.NewNop(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	return mux
}

func attributesJSON(n int) string {
	attrs := make(map[string]string, n)
	for i := 0; i < n; i++ {
		attrs[fmt.Sprintf("k%04d", i)] = "v"
	}
	encoded, err := json.Marshal(attrs)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func attributeMap(n int) map[string]string {
	attrs := make(map[string]string, n)
	for i := 0; i < n; i++ {
		attrs[fmt.Sprintf("k%04d", i)] = "v"
	}
	return attrs
}

// tagFilter is a service predicate plus n attribute equalities. Cassandra
// declares no filter support, so the query service rewrites those equalities
// into the legacy attribute map before the reader sees them.
func tagFilter(n int) *ast.Call {
	var b builder.Predicate
	parts := make([]*ast.Call, 0, n+1)
	parts = append(parts, b.Resource().Service.Eq("frontend"))
	for i := 0; i < n; i++ {
		parts = append(parts, b.Attr(fmt.Sprintf("k%04d", i)).Eq("v"))
	}
	return b.And(parts...)
}

func filterJSON(t *testing.T, filter *ast.Call) string {
	t.Helper()
	encoded, err := expressionproto.CallToProto(filter)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, new(jsonpb.Marshaler).Marshal(&buf, encoded))
	return buf.String()
}

func searchWindow() (time.Time, time.Time) {
	start := time.Unix(1_700_000_000, 0).UTC()
	return start, start.Add(time.Hour)
}

func attributeQuery(n int) url.Values {
	start, end := searchWindow()
	q := url.Values{}
	q.Set(paramServiceName, "frontend")
	q.Set(paramTimeMin, start.Format(time.RFC3339Nano))
	q.Set(paramTimeMax, end.Format(time.RFC3339Nano))
	q.Set(paramSearchDepth, strconv.FormatUint(uint64(tracestore.MaxSearchDepth), 10))
	q.Set(paramAttributes, attributesJSON(n))
	return q
}

func filterQuery(t *testing.T, n int) url.Values {
	t.Helper()
	start, end := searchWindow()
	q := url.Values{}
	q.Set(paramTimeMin, start.Format(time.RFC3339Nano))
	q.Set(paramTimeMax, end.Format(time.RFC3339Nano))
	q.Set(paramSearchDepth, strconv.FormatUint(uint64(tracestore.MaxSearchDepth), 10))
	q.Set(paramFilter, filterJSON(t, tagFilter(n)))
	return q
}

func httpSearch(handler http.Handler, route string, query url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, route+"?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestHTTPAttributesAreCappedBeforeStorage(t *testing.T) {
	routes := []struct {
		name   string
		route  string
		served int
	}{
		{"find traces", routeFindTraces, http.StatusNotFound},
		// An empty summary page is a successful response. A trace search with no
		// hits is not: the trace endpoint answers 404.
		{"find trace summaries", routeFindSummaries, http.StatusOK},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			t.Run("a search at the cap reaches storage once", func(t *testing.T) {
				spy := newStorageSpy()
				rec := httpSearch(spy.httpHandler(), route.route, attributeQuery(maxTagPredicates))
				require.Equal(t, route.served, rec.Code)
				require.Equal(t, 1, spy.calls)
				require.Equal(t, maxTagPredicates, spy.attrs)
				require.Equal(t, tracestore.MaxSearchDepth, spy.depth)
			})
			t.Run("one predicate over the cap never reaches storage", func(t *testing.T) {
				spy := newStorageSpy()
				rec := httpSearch(spy.httpHandler(), route.route, attributeQuery(maxTagPredicates+1))
				require.Zero(t, spy.calls)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				spy.reader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
				spy.reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
			})
			t.Run("thousands of attributes never reach storage", func(t *testing.T) {
				spy := newStorageSpy()
				rec := httpSearch(spy.httpHandler(), route.route, attributeQuery(2000))
				require.Zero(t, spy.calls)
				require.Equal(t, http.StatusBadRequest, rec.Code)
			})
		})
	}
}

func TestHTTPFilterTagPredicatesAreCappedBeforeStorage(t *testing.T) {
	routes := []struct {
		name   string
		route  string
		served int
	}{
		{"find traces", routeFindTraces, http.StatusNotFound},
		{"find trace summaries", routeFindSummaries, http.StatusOK},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			t.Run("a filter at the cap is rewritten and served", func(t *testing.T) {
				spy := newStorageSpy()
				rec := httpSearch(spy.httpHandler(), route.route, filterQuery(t, maxTagPredicates))
				require.Equal(t, route.served, rec.Code)
				require.Equal(t, 1, spy.calls)
				require.Equal(t, maxTagPredicates, spy.attrs)
				require.Equal(t, tracestore.MaxSearchDepth, spy.depth)
			})
			t.Run("a filter over the cap never reaches storage", func(t *testing.T) {
				spy := newStorageSpy()
				rec := httpSearch(spy.httpHandler(), route.route, filterQuery(t, maxTagPredicates+1))
				require.Zero(t, spy.calls)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				spy.reader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
				spy.reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
			})
		})
	}
}

func TestGRPCAttributesAreCappedBeforeStorage(t *testing.T) {
	start, end := searchWindow()
	cases := []struct {
		name string
		call func(t *testing.T, client api_v3.QueryServiceClient, n int) error
	}{
		{
			name: "FindTraces",
			call: func(t *testing.T, client api_v3.QueryServiceClient, n int) error {
				t.Helper()
				stream, err := client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
					Query: &api_v3.TraceQueryParameters{
						ServiceName:  "frontend",
						Attributes:   attributeMap(n),
						StartTimeMin: start,
						StartTimeMax: end,
						SearchDepth:  int32(tracestore.MaxSearchDepth),
					},
				})
				require.NoError(t, err)
				_, err = stream.Recv()
				return err
			},
		},
		{
			name: "FindTraceSummaries",
			call: func(t *testing.T, client api_v3.QueryServiceClient, n int) error {
				t.Helper()
				stream, err := client.FindTraceSummaries(context.Background(), &api_v3.FindTraceSummariesRequest{
					Query: &api_v3.TraceQueryParameters{
						ServiceName:  "frontend",
						Attributes:   attributeMap(n),
						StartTimeMin: start,
						StartTimeMax: end,
						SearchDepth:  int32(tracestore.MaxSearchDepth),
					},
				})
				require.NoError(t, err)
				_, err = stream.Recv()
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("a search at the cap reaches storage once", func(t *testing.T) {
				tsc := newTestServerClient(t)
				spy := &storageSpy{reader: tsc.reader}
				tsc.reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					query := args.Get(1).(tracestore.TraceQueryParams)
					spy.calls++
					spy.attrs = query.Attributes.Len()
					spy.depth = query.SearchDepth
				}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Once()

				err := tc.call(t, tsc.client, maxTagPredicates)
				// An empty trace search ends the stream. An empty summary page is a
				// response. Either one means the search was accepted.
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
				}
				require.Equal(t, 1, spy.calls)
				require.Equal(t, maxTagPredicates, spy.attrs)
				require.Equal(t, tracestore.MaxSearchDepth, spy.depth)
			})
			t.Run("one predicate over the cap never reaches storage", func(t *testing.T) {
				tsc := newTestServerClient(t)
				var calls int
				tsc.reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
					calls++
				}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()

				err := tc.call(t, tsc.client, maxTagPredicates+1)
				require.Zero(t, calls)
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				tsc.reader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
				tsc.reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
			})
		})
	}
}

func TestGRPCFilterTagPredicatesAreCappedBeforeStorage(t *testing.T) {
	start, end := searchWindow()
	filterOf := func(t *testing.T, n int) *expressionproto.Call {
		t.Helper()
		encoded, err := expressionproto.CallToProto(tagFilter(n))
		require.NoError(t, err)
		return encoded
	}
	request := func(t *testing.T, n int) *api_v3.TraceQueryParameters {
		t.Helper()
		return &api_v3.TraceQueryParameters{
			StartTimeMin: start,
			StartTimeMax: end,
			SearchDepth:  int32(tracestore.MaxSearchDepth),
			Filter:       filterOf(t, n),
		}
	}

	t.Run("a filter at the cap is rewritten and served", func(t *testing.T) {
		tsc := newTestServerClient(t)
		var calls, attrs int
		var depth uint32
		tsc.reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			query := args.Get(1).(tracestore.TraceQueryParams)
			calls++
			attrs = query.Attributes.Len()
			depth = query.SearchDepth
			require.Equal(t, "frontend", query.ServiceName)
			require.Nil(t, query.Filter)
		}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Once()

		stream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
			Query: request(t, maxTagPredicates),
		})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, 1, calls)
		require.Equal(t, maxTagPredicates, attrs)
		require.Equal(t, tracestore.MaxSearchDepth, depth)
	})

	t.Run("a filter over the cap never reaches storage", func(t *testing.T) {
		tsc := newTestServerClient(t)
		var calls int
		tsc.reader.On("FindTraces", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			calls++
		}).Return(iter.Seq2[[]ptrace.Traces, error](func(func([]ptrace.Traces, error) bool) {})).Maybe()

		stream, err := tsc.client.FindTraces(context.Background(), &api_v3.FindTracesRequest{
			Query: request(t, maxTagPredicates+1),
		})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Zero(t, calls)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		tsc.reader.AssertNotCalled(t, "FindTraces", mock.Anything, mock.Anything)
		tsc.reader.AssertNotCalled(t, "FindTraceSummaries", mock.Anything, mock.Anything)
	})
}
