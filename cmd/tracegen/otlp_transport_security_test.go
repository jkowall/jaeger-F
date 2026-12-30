// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// exporterHeaderName is the standard OTLP header the operator attaches.
// exporterHeaderPlaceholder is a stand-in for that header's value.
const (
	exporterHeaderName        = "Authorization"
	exporterHeaderPlaceholder = "placeholder"
)

// TestOTLPExportHonorsTransportSecurity checks that tracegen's OTLP clients
// keep TLS when the operator sets an https endpoint and turns the insecure
// setting off. A plaintext collector must not receive the spans or the
// exporter header. These tests fail while createOtelExporter forces insecure
// mode on after the environment configuration is applied.
func TestOTLPExportHonorsTransportSecurity(t *testing.T) {
	t.Run("otlp-http", func(t *testing.T) {
		for _, exporterType := range []string{"otlp", "otlp-http"} {
			t.Run(exporterType, func(t *testing.T) {
				t.Run("endpoint", func(t *testing.T) {
					assertHTTPExportStaysEncrypted(t, exporterType, false)
				})
				t.Run("traces-endpoint", func(t *testing.T) {
					assertHTTPExportStaysEncrypted(t, exporterType, true)
				})
			})
		}
	})

	t.Run("otlp-grpc", func(t *testing.T) {
		t.Run("endpoint", func(t *testing.T) {
			assertGRPCExportStaysEncrypted(t, false)
		})
		t.Run("traces-endpoint", func(t *testing.T) {
			assertGRPCExportStaysEncrypted(t, true)
		})
	})
}

func assertHTTPExportStaysEncrypted(t *testing.T, exporterType string, signalSpecific bool) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var capture cleartextCapture
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, "read failed", http.StatusBadRequest)
				return
			}
			if r.TLS != nil {
				w.WriteHeader(http.StatusOK)
				return
			}
			spans := otlpSpanCount(body)
			header := r.Header.Get(exporterHeaderName) == exporterHeaderPlaceholder
			capture.record(spans > 0, header)
			w.WriteHeader(http.StatusOK)
		}),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: 2 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	})

	configureSecureOTLPEnv(t, "https://"+ln.Addr().String(), signalSpecific)
	exportTracegenSpans(t, exporterType)

	if spans, header := capture.observed(); spans || header {
		t.Fatalf("%s export was accepted as cleartext HTTP by a plaintext listener after an https endpoint and insecure=false (spans=%t header=%t)", exporterType, spans, header)
	}
}

func assertGRPCExportStaysEncrypted(t *testing.T, signalSpecific bool) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var capture cleartextCapture
	gsrv := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(gsrv, &plaintextTraceService{capture: &capture})
	go func() { _ = gsrv.Serve(ln) }()
	t.Cleanup(gsrv.Stop)

	configureSecureOTLPEnv(t, "https://"+ln.Addr().String(), signalSpecific)
	exportTracegenSpans(t, "otlp-grpc")

	if spans, header := capture.observed(); spans || header {
		t.Fatalf("otlp-grpc export was accepted by a plaintext gRPC server after an https endpoint and insecure=false (spans=%t header=%t)", spans, header)
	}
}

// configureSecureOTLPEnv sets the standard OTLP environment the operator uses
// to require transport security and attach an exporter header. When
// signalSpecific is set, the traces-specific variables select the endpoint;
// otherwise the generic endpoint variables do. A non-matching generic
// endpoint is installed in the signal-specific case so an export that ignored
// the traces endpoint would not hit this listener.
func configureSecureOTLPEnv(t *testing.T, httpsEndpoint string, signalSpecific bool) {
	t.Helper()

	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_CLIENT_KEY",
		"OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY",
		"OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_COMPRESSION",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
	} {
		t.Setenv(key, "")
	}

	header := fmt.Sprintf("%s=%s", exporterHeaderName, exporterHeaderPlaceholder)
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "1500")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "1500")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_INSECURE", "false")
	if signalSpecific {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://127.0.0.1:1")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", httpsEndpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", header)
		return
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", httpsEndpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", header)
}

func exportTracegenSpans(t *testing.T, exporterType string) {
	t.Helper()

	exp, err := createOtelExporter(exporterType)
	if err != nil {
		t.Fatalf("createOtelExporter(%s): %v", exporterType, err)
	}
	t.Cleanup(func() {
		_ = exp.Shutdown(context.Background())
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
		defer func() { _ = tp.Shutdown(context.Background()) }()
		_, span := tp.Tracer("tracegen").Start(context.Background(), "generated-span")
		span.End()
		_ = tp.ForceFlush(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("export did not finish")
	}
}

type cleartextCapture struct {
	mu     sync.Mutex
	spans  bool
	header bool
}

func (c *cleartextCapture) record(spans, header bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if spans {
		c.spans = true
	}
	if header {
		c.header = true
	}
}

func (c *cleartextCapture) observed() (spans, header bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spans, c.header
}

func otlpSpanCount(body []byte) int {
	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		return 0
	}
	n := 0
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			n += len(ss.GetSpans())
		}
	}
	return n
}

type plaintextTraceService struct {
	coltracepb.UnimplementedTraceServiceServer
	capture *cleartextCapture
}

func (s *plaintextTraceService) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	n := 0
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			n += len(ss.GetSpans())
		}
	}
	md, _ := metadata.FromIncomingContext(ctx)
	header := false
	for _, v := range md.Get("authorization") {
		if v == exporterHeaderPlaceholder {
			header = true
			break
		}
	}
	s.capture.record(n > 0, header)
	return &coltracepb.ExportTraceServiceResponse{}, nil
}
