// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/zapr"
	"go.opentelemetry.io/contrib/samplers/jaegerremote"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
	"github.com/jaegertracing/jaeger/internal/tracegen"
	"github.com/jaegertracing/jaeger/internal/version"
)

var flagAdaptiveSamplingEndpoint string

func main() {
	zc := zap.NewDevelopmentConfig()
	zc.Level = zap.NewAtomicLevelAt(zapcore.Level(-8)) // level used by OTEL's Debug()
	logger, err := zc.Build()
	if err != nil {
		panic(err)
	}
	otel.SetLogger(zapr.NewLogger(logger))

	fs := flag.CommandLine
	cfg := new(tracegen.Config)
	cfg.Flags(fs)
	fs.StringVar(
		&flagAdaptiveSamplingEndpoint,
		"adaptive-sampling",
		"",
		"HTTP endpoint to use to retrieve sampling strategies, "+
			"e.g. http://localhost:14268/api/sampling. "+
			"When not specified a standard SDK sampler will be used "+
			"(see OTEL_TRACES_SAMPLER env var in OTEL docs)",
	)
	flag.Parse()

	logger.Info(version.Get().String())

	otel.SetTextMapPropagator(propagation.TraceContext{})

	tracers, shutdown := createTracers(cfg, logger)
	defer shutdown(context.Background())

	if err := tracegen.Run(cfg, tracers, logger); err != nil {
		logger.Fatal("trace generation failed", zap.Error(err))
	}
}

func createTracers(cfg *tracegen.Config, logger *zap.Logger) ([]trace.Tracer, func(context.Context) error) {
	if cfg.Services < 1 {
		cfg.Services = 1
	}
	var shutdown []func(context.Context) error
	var tracers []trace.Tracer
	for s := 0; s < cfg.Services; s++ {
		svc := cfg.Service
		if cfg.Services > 1 {
			svc = fmt.Sprintf("%s-%02d", svc, s)
		}

		exp, err := createOtelExporter(cfg.TraceExporter)
		if err != nil {
			logger.Sugar().Fatalf("cannot create trace exporter %s: %s", cfg.TraceExporter, err)
		}
		logger.Sugar().Infof("using %s trace exporter for service %s", cfg.TraceExporter, svc)

		res, err := resource.New(
			context.Background(),
			resource.WithAttributes(otelsemconv.ServiceNameAttribute(svc)),
			resource.WithTelemetrySDK(),
			resource.WithHost(),
			resource.WithOSType(),
		)
		if err != nil {
			logger.Sugar().Fatalf("resource creation failed: %s", err)
		}

		opts := []sdktrace.TracerProviderOption{
			sdktrace.WithBatcher(exp, sdktrace.WithBlocking()),
			sdktrace.WithResource(res),
		}
		if flagAdaptiveSamplingEndpoint != "" {
			jaegerRemoteSampler := jaegerremote.New(
				svc,
				jaegerremote.WithSamplingServerURL(flagAdaptiveSamplingEndpoint),
				jaegerremote.WithSamplingRefreshInterval(5*time.Second),
				jaegerremote.WithInitialSampler(sdktrace.TraceIDRatioBased(0.5)),
			)
			opts = append(opts, sdktrace.WithSampler(jaegerRemoteSampler))
			logger.Sugar().Infof("using adaptive sampling URL: %s", flagAdaptiveSamplingEndpoint)
		}
		tp := sdktrace.NewTracerProvider(opts...)
		tracers = append(tracers, tp.Tracer(cfg.Service))
		shutdown = append(shutdown, tp.Shutdown)
	}
	return tracers, func(ctx context.Context) error {
		var errs []error
		for _, f := range shutdown {
			errs = append(errs, f(ctx))
		}
		return errors.Join(errs...)
	}
}

func createOtelExporter(exporterType string) (sdktrace.SpanExporter, error) {
	var exporter sdktrace.SpanExporter
	var err error
	switch exporterType {
	case "jaeger":
		return nil, errors.New("jaeger exporter is no longer supported, please use otlp")
	case "otlp", "otlp-http":
		var opts []otlptracehttp.Option
		if !otlpTransportConfigured() {
			opts = append(opts, otlptracehttp.WithInsecure())
		}
		exporter, err = otlptrace.New(context.Background(), otlptracehttp.NewClient(opts...))
	case "otlp-grpc":
		var opts []otlptracegrpc.Option
		if !otlpTransportConfigured() {
			opts = append(opts, otlptracegrpc.WithInsecure())
		}
		exporter, err = otlptrace.New(context.Background(), otlptracegrpc.NewClient(opts...))
	case "stdout":
		exporter, err = stdouttrace.New()
	default:
		return nil, fmt.Errorf("unrecognized exporter type %s", exporterType)
	}
	return exporter, err
}

// otlpTransportConfigured reports whether the operator set any of the standard
// OTLP variables that decide the collector address or transport security.
// Client options override those variables, so insecure mode may only be
// supplied as the default for the built-in localhost endpoint; otherwise an
// https endpoint or an insecure=false setting would be silently downgraded.
func otlpTransportConfigured() bool {
	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}
