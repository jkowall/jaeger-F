// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerquery_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	coltelemetry "go.opentelemetry.io/collector/service/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/querysvc"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerstorage"
	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/telemetryfactory"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	ctracestore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
)

// searchFilterValue is the tag value a query client sends. It is a placeholder,
// not a credential. It must not come back on any exported span.
const searchFilterValue = "filter-value-7f3a"

// TestTagSearchDoesNotExportFilterValue drives a tag search from the query HTTP
// API through the Cassandra span reader and the tracer the storage extension is
// given. The filter value is a query parameter, not trace data, so it must not
// be present on the OTLP spans that tracer exports, nor on the Cassandra span
// model the storage writer builds from those spans.
func TestTagSearchDoesNotExportFilterValue(t *testing.T) {
	ctx := context.Background()
	captured := &otlpCapture{}
	endpoint := startOTLPCollector(t, captured)

	// jtracer.NewProvider, used by the telemetry factory, reads this endpoint
	// when it builds the OTLP exporter. Leave the sampler unset so the SDK
	// default (parent-based, always on) applies.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+endpoint)
	t.Setenv("OTEL_TRACES_SAMPLER", "")

	telFactory := telemetryfactory.NewFactory()
	tp, err := telFactory.CreateTracerProvider(ctx, coltelemetry.TracerSettings{}, telFactory.CreateDefaultConfig())
	require.NoError(t, err)
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			require.NoError(t, tp.Shutdown(context.Background()))
		})
	}
	t.Cleanup(shutdown)

	// CreateTraceReader asks the storage extension's TracerProvider for this
	// tracer. The collector injects otelcol.component.id on that call; the
	// telemetry factory returns its real, exporting provider only for
	// jaeger_storage.
	readerTracer := tp.Tracer("cSpanStore.SpanReader", trace.WithInstrumentationAttributes(
		attribute.String("otelcol.component.id", jaegerstorage.ID.String()),
	))
	core, err := spanstore.NewSpanReader(tagSearchSession(), metrics.NullFactory, zap.NewNop(), readerTracer)
	require.NoError(t, err)

	querySvc := querysvc.NewQueryService(ctracestore.NewTraceReader(core), nil, querysvc.QueryServiceOptions{})
	gateway := &apiv3.HTTPGateway{QueryService: querySvc, Logger: zap.NewNop()}
	mux := http.NewServeMux()
	gateway.RegisterRoutes(mux)

	now := time.Now().UTC()
	query := url.Values{}
	query.Set("query.serviceName", "checkout")
	query.Set("query.startTimeMin", now.Add(-time.Hour).Format(time.RFC3339Nano))
	query.Set("query.startTimeMax", now.Format(time.RFC3339Nano))
	query.Set("query.attributes", `{"account.id":"`+searchFilterValue+`"}`)
	req := httptest.NewRequest(http.MethodGet, "/api/v3/traces?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	require.Equalf(t, http.StatusNotFound, rec.Code, "tag search did not complete: %s", rec.Body.String())

	shutdown()
	exported := captured.traces()

	var leaked []string
	for _, td := range exported {
		leaked = append(leaked, otlpValuePaths(td, searchFilterValue)...)
		for _, span := range ctracestore.ToDBModel(td) {
			leaked = append(leaked, storedValuePaths(span, searchFilterValue)...)
		}
	}
	require.Empty(t, leaked, "search filter value was copied onto exported telemetry")
}

// tagSearchSession answers the operation-name table probe and the tag-index
// lookup with an empty result. The filter value never has to reach Cassandra
// for the reader to record it.
func tagSearchSession() cassandra.Session {
	session := &mocks.Session{}

	tableCheck := &mocks.Query{}
	tableCheck.On("Exec").Return(nil)
	session.On("Query", mock.MatchedBy(func(stmt string) bool {
		return strings.Contains(stmt, "operation_names")
	})).Return(tableCheck)

	iter := &mocks.Iterator{}
	iter.On("Scan", mock.Anything).Return(false)
	iter.On("Close").Return(nil)
	tagQuery := &mocks.Query{}
	tagQuery.On("PageSize", mock.Anything).Return(tagQuery)
	tagQuery.On("Iter").Return(iter)
	session.On("Query", mock.MatchedBy(func(stmt string) bool {
		return strings.Contains(stmt, "tag_index")
	}), mock.Anything).Return(tagQuery)
	return session
}

type otlpCapture struct {
	ptraceotlp.UnimplementedGRPCServer
	mu  sync.Mutex
	got []ptrace.Traces
}

func (c *otlpCapture) Export(_ context.Context, req ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	clone := ptrace.NewTraces()
	req.Traces().CopyTo(clone)
	c.mu.Lock()
	c.got = append(c.got, clone)
	c.mu.Unlock()
	return ptraceotlp.NewExportResponse(), nil
}

func (c *otlpCapture) traces() []ptrace.Traces {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]ptrace.Traces, len(c.got))
	copy(out, c.got)
	return out
}

func startOTLPCollector(t *testing.T, capture *otlpCapture) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	ptraceotlp.RegisterGRPCServer(server, capture)
	go func() {
		_ = server.Serve(lis)
	}()
	t.Cleanup(func() {
		server.GracefulStop()
	})
	return lis.Addr().String()
}

func otlpValuePaths(td ptrace.Traces, value string) []string {
	var found []string
	resourceSpans := td.ResourceSpans()
	for i := 0; i < resourceSpans.Len(); i++ {
		rs := resourceSpans.At(i)
		noteMap(&found, "resource", rs.Resource().Attributes(), value)
		scopeSpans := rs.ScopeSpans()
		for j := 0; j < scopeSpans.Len(); j++ {
			spans := scopeSpans.At(j).Spans()
			for k := 0; k < spans.Len(); k++ {
				span := spans.At(k)
				prefix := "span " + span.Name()
				noteString(&found, prefix+".name", span.Name(), value)
				noteString(&found, prefix+".status", span.Status().Message(), value)
				noteMap(&found, prefix, span.Attributes(), value)
				events := span.Events()
				for n := 0; n < events.Len(); n++ {
					event := events.At(n)
					noteString(&found, prefix+".event", event.Name(), value)
					noteMap(&found, prefix+".event", event.Attributes(), value)
				}
			}
		}
	}
	return found
}

func storedValuePaths(span dbmodel.Span, value string) []string {
	var found []string
	prefix := "stored span " + span.OperationName
	noteString(&found, prefix+".name", span.OperationName, value)
	noteString(&found, prefix+".service", span.ServiceName, value)
	noteTags(&found, prefix+".tag", span.Tags, value)
	noteTags(&found, prefix+".process", span.Process.Tags, value)
	for _, log := range span.Logs {
		noteTags(&found, prefix+".log", log.Fields, value)
	}
	return found
}

func noteMap(found *[]string, prefix string, attrs pcommon.Map, value string) {
	for key, attr := range attrs.All() {
		noteString(found, prefix+" attribute "+key, attr.AsString(), value)
	}
}

func noteTags(found *[]string, prefix string, tags []dbmodel.KeyValue, value string) {
	for _, tag := range tags {
		noteString(found, prefix+" "+tag.Key, tag.Key, value)
		noteString(found, prefix+" "+tag.Key, tag.ValueString, value)
		noteString(found, prefix+" "+tag.Key, string(tag.ValueBinary), value)
	}
}

func noteString(found *[]string, where, text, value string) {
	if value != "" && strings.Contains(text, value) {
		*found = append(*found, where)
	}
}
