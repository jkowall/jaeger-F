// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package apiv3

import (
	"bytes"
	"context"
	"encoding/binary"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/proto/api_v3"
	depstoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/depstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	tracestoremocks "github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v2/v1adapter"
)

// HTTP /api/v3 and gRPC v3 both pull a trace through QueryService and, on the
// HTTP side, buffer every yielded chunk before writing the response. A bounded
// service must stop the storage iterator once max_trace_size spans have been
// read, including when rawTraces is set. These tests fail until that is true.

const (
	httpAssemblyCap   = 4
	httpAssemblySpans = 20
)

func TestBoundedTraceAssemblyHTTPGetTrace(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(httpRawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				status, spans, reads := httpGetTrace(t, raw, 3, false)
				require.Equal(t, http.StatusOK, status)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				status, spans, reads := httpGetTrace(t, raw, httpAssemblySpans, false)
				assertHTTPAssemblyStopped(t, status, spans, reads)
			})
			t.Run("one storage chunk bigger than the cap", func(t *testing.T) {
				status, spans, reads := httpGetTrace(t, raw, httpAssemblySpans, true)
				require.LessOrEqual(t, reads, 1)
				assertHTTPSpanCountBounded(t, status, spans)
			})
		})
	}
}

func TestBoundedTraceAssemblyHTTPFindTraces(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(httpRawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				status, spans, reads := httpFind(t, "/api/v3/traces", raw, false, 3)
				require.Equal(t, http.StatusOK, status)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				status, spans, reads := httpFind(t, "/api/v3/traces", raw, false, httpAssemblySpans)
				assertHTTPAssemblyStopped(t, status, spans, reads)
			})
		})
	}
}

func TestBoundedTraceAssemblyHTTPFindTraceSummaries(t *testing.T) {
	t.Run("unpaginated fallback", func(t *testing.T) {
		t.Run("under the cap", func(t *testing.T) {
			status, spans, reads := httpFind(t, "/api/v3/trace-summaries", false, false, 3)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, 3, spans)
			require.Equal(t, 3, reads)
		})
		t.Run("one span per storage chunk", func(t *testing.T) {
			status, spans, reads := httpFind(t, "/api/v3/trace-summaries", false, false, httpAssemblySpans)
			assertHTTPAssemblyStopped(t, status, spans, reads)
		})
	})
	t.Run("paginated fallback", func(t *testing.T) {
		t.Run("under the cap", func(t *testing.T) {
			status, spans, reads := httpFind(t, "/api/v3/trace-summaries", false, true, 3)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, 3, spans)
			require.Equal(t, 3, reads)
		})
		t.Run("one span per storage chunk", func(t *testing.T) {
			status, spans, reads := httpFind(t, "/api/v3/trace-summaries", false, true, httpAssemblySpans)
			assertHTTPAssemblyStopped(t, status, spans, reads)
		})
	})
}

func TestBoundedTraceAssemblyGRPCV3GetTrace(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(httpRawName(raw), func(t *testing.T) {
			t.Run("under the cap", func(t *testing.T) {
				spans, reads, err := grpcV3GetTrace(t, raw, 3, false)
				require.NoError(t, err)
				require.Equal(t, 3, spans)
				require.Equal(t, 3, reads)
			})
			t.Run("one span per storage chunk", func(t *testing.T) {
				spans, reads, err := grpcV3GetTrace(t, raw, httpAssemblySpans, false)
				require.Positive(t, reads)
				require.LessOrEqual(t, reads, httpAssemblyCap+1)
				require.LessOrEqual(t, spans, httpAssemblyCap)
				if err == nil {
					require.Positive(t, spans)
				}
			})
		})
	}
}

func assertHTTPAssemblyStopped(t *testing.T, status, spans, reads int) {
	t.Helper()
	require.Positive(t, reads, "the storage iterator was never read")
	require.LessOrEqual(t, reads, httpAssemblyCap+1, "status=%d spans=%d", status, spans)
	require.Less(t, reads, httpAssemblySpans)
	assertHTTPSpanCountBounded(t, status, spans)
}

func assertHTTPSpanCountBounded(t *testing.T, status, spans int) {
	t.Helper()
	require.LessOrEqual(t, spans, httpAssemblyCap, "status=%d", status)
	if status == http.StatusOK {
		require.Positive(t, spans)
	}
}

func httpGetTrace(t *testing.T, raw bool, n int, oneChunk bool) (int, int, int) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(httpChunkSeq(&reads, httpAssemblyTraceID, n, oneChunk)).Once()
	body, status := serveQuery(t, reader, "/api/v3/traces/"+httpTraceIDString()+"?"+rawQuery(raw, false))
	return status, bodySpanCount(t, body), reads
}

func httpFind(t *testing.T, path string, raw, paginated bool, n int) (int, int, int) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	if paginated {
		original := querysvc.PaginationGate.IsEnabled()
		require.NoError(t, featuregate.GlobalRegistry().Set(querysvc.PaginationGate.ID(), true))
		t.Cleanup(func() {
			require.NoError(t, featuregate.GlobalRegistry().Set(querysvc.PaginationGate.ID(), original))
		})
		reader.On("SearchCapabilities", mock.Anything).
			Return(tracestore.SearchCapabilities{Paginated: true}, nil).Maybe()
	}
	reader.On("FindTraceSummaries", mock.Anything, mock.Anything).
		Return((tracestore.UnsupportedTraceSummaries{}).FindTraceSummaries(context.Background(), tracestore.TraceQueryParams{})).Maybe()
	if paginated {
		reader.On("FindTraceIDs", mock.Anything, mock.Anything).
			Return(httpTraceIDPage()).Once()
		reader.On("GetTraces", mock.Anything, mock.Anything).
			Return(httpChunkSeq(&reads, httpAssemblyTraceID, n, false)).Once()
	} else {
		reader.On("FindTraces", mock.Anything, mock.Anything).
			Return(httpChunkSeq(&reads, httpAssemblyTraceID, n, false)).Once()
	}
	q := url.Values{}
	q.Set("query.serviceName", "frontend")
	q.Set("query.startTimeMin", httpWindowMin.Format(time.RFC3339Nano))
	q.Set("query.startTimeMax", httpWindowMax.Format(time.RFC3339Nano))
	if raw {
		q.Set("query.rawTraces", "true")
	}
	if paginated {
		q.Set("query.pagination.pageSize", "10")
	}
	body, status := serveQuery(t, reader, path+"?"+q.Encode())
	if path == "/api/v3/trace-summaries" {
		return status, summarySpanCount(t, body), reads
	}
	return status, bodySpanCount(t, body), reads
}

func grpcV3GetTrace(t *testing.T, raw bool, n int, oneChunk bool) (int, int, error) {
	t.Helper()
	reads := 0
	reader := &tracestoremocks.Reader{}
	reader.On("GetTraces", mock.Anything, mock.Anything).
		Return(httpChunkSeq(&reads, httpAssemblyTraceID, n, oneChunk)).Once()
	h := &Handler{QueryService: newBoundedQuery(reader)}
	stream := &countingTraceStream{}
	err := h.GetTrace(&api_v3.GetTraceRequest{
		TraceId:   httpTraceIDString(),
		RawTraces: raw,
	}, stream)
	return stream.spans, reads, err
}

func serveQuery(t *testing.T, reader *tracestoremocks.Reader, target string) (*bytes.Buffer, int) {
	t.Helper()
	gw := &HTTPGateway{
		QueryService: newBoundedQuery(reader),
		Logger:       zap.NewNop(),
		Tracer:       nooptrace.NewTracerProvider(),
	}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Body, rec.Code
}

func newBoundedQuery(reader tracestore.Reader) *querysvc.QueryService {
	return querysvc.NewQueryService(reader, &depstoremocks.Reader{}, querysvc.QueryServiceOptions{
		MaxTraceSize: httpAssemblyCap,
	})
}

func bodySpanCount(t *testing.T, body *bytes.Buffer) int {
	t.Helper()
	var wrapper api_v3.GRPCGatewayWrapper
	if err := jsonpb.Unmarshal(bytes.NewReader(body.Bytes()), &wrapper); err != nil || wrapper.Result == nil {
		return 0
	}
	return wrapper.Result.ToTraces().SpanCount()
}

func summarySpanCount(t *testing.T, body *bytes.Buffer) int {
	t.Helper()
	var resp api_v3.FindTraceSummariesResponse
	if err := jsonpb.Unmarshal(bytes.NewReader(body.Bytes()), &resp); err != nil {
		return 0
	}
	n := 0
	for _, summary := range resp.Summaries {
		n += int(summary.GetSpanCount())
	}
	return n
}

type countingTraceStream struct {
	grpc.ServerStream
	spans int
}

func (*countingTraceStream) Context() context.Context { return context.Background() }

func (s *countingTraceStream) Send(td *jptrace.TracesData) error {
	s.spans += td.ToTraces().SpanCount()
	return nil
}

func httpChunkSeq(reads *int, traceID pcommon.TraceID, n int, oneChunk bool) iter.Seq2[[]ptrace.Traces, error] {
	return func(yield func([]ptrace.Traces, error) bool) {
		if oneChunk {
			*reads++
			yield([]ptrace.Traces{httpAssemblyTrace(traceID, n, 0)}, nil)
			return
		}
		for i := 0; i < n; i++ {
			*reads++
			if !yield([]ptrace.Traces{httpAssemblyTrace(traceID, 1, i)}, nil) {
				return
			}
		}
	}
}

func httpTraceIDPage() iter.Seq2[tracestore.PageChunk[[]tracestore.FoundTraceID], error] {
	return func(yield func(tracestore.PageChunk[[]tracestore.FoundTraceID], error) bool) {
		yield(tracestore.PageChunk[[]tracestore.FoundTraceID]{
			Results: []tracestore.FoundTraceID{{TraceID: httpAssemblyTraceID}},
		}, nil)
	}
}

func httpAssemblyTrace(traceID pcommon.TraceID, spans, offset int) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("service.name", "frontend")
	ss := rs.ScopeSpans().AppendEmpty()
	for i := 0; i < spans; i++ {
		span := ss.Spans().AppendEmpty()
		span.SetTraceID(traceID)
		var sid [8]byte
		binary.BigEndian.PutUint64(sid[:], uint64(offset+i+1))
		span.SetSpanID(sid)
		span.SetName("op")
		span.SetStartTimestamp(httpAssemblyStart)
		span.SetEndTimestamp(httpAssemblyStart + pcommon.Timestamp(time.Millisecond))
	}
	return td
}

func httpTraceIDString() string {
	return v1adapter.ToV1TraceID(httpAssemblyTraceID).String()
}

func rawQuery(raw, paginated bool) string {
	q := url.Values{}
	if raw {
		q.Set("rawTraces", "true")
	}
	if paginated {
		q.Set("query.pagination.pageSize", "10")
	}
	return q.Encode()
}

func httpRawName(raw bool) string {
	if raw {
		return "raw traces"
	}
	return "aggregated"
}

var (
	httpAssemblyTraceID = pcommon.TraceID{15: 1}
	httpWindowMin       = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	httpWindowMax       = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	httpAssemblyStart   = pcommon.NewTimestampFromTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
)
