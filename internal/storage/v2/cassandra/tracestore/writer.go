// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

var _ tracestore.Writer = &TraceWriter{}

type TraceWriter struct {
	writer spanstore.CoreSpanWriter
}

func NewTraceWriter(
	session cassandra.Session,
	writeCacheTTL time.Duration,
	metricsFactory metrics.Factory,
	logger *zap.Logger,
	options ...spanstore.Option,
) (*TraceWriter, error) {
	writer, err := spanstore.NewSpanWriter(session, writeCacheTTL, metricsFactory, logger, options...)
	if err != nil {
		return nil, err
	}
	return &TraceWriter{writer: writer}, nil
}

// WriteTraces writes every span of td. A span whose operation is refused by
// the operation catalog is still stored and indexed. When those refusals are
// the only failures, they are returned as a *tracestore.RejectedSpansError that
// names no spans, so a caller that acknowledges such an error (the dead-letter
// connector) does not retry a batch that would be refused the same way again.
func (t *TraceWriter) WriteTraces(_ context.Context, td ptrace.Traces) error {
	dbSpans := ToDBModel(td)
	var errs, catalogErrs error
	for i := range dbSpans {
		err := t.writer.WriteSpan(&dbSpans[i])
		switch {
		case err == nil:
		case errors.Is(err, spanstore.ErrOperationNotCataloged):
			catalogErrs = errors.Join(catalogErrs, err)
		default:
			errs = errors.Join(errs, err)
		}
	}
	if errs != nil {
		return errors.Join(errs, catalogErrs)
	}
	if catalogErrs != nil {
		return &tracestore.RejectedSpansError{Err: catalogErrs}
	}
	return nil
}

func (t *TraceWriter) Close() error {
	return t.writer.Close()
}
