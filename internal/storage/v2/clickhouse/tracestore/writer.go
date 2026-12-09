// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v2/clickhouse/tracestore/dbmodel"
)

// The spans table is partitioned by the day of start_time, which the sender chooses, so
// the writer bounds the days it inserts: each distinct day is a partition with at least
// one part, and ClickHouse slows down and then refuses inserts as partitions accumulate.
const (
	// defaultMaxSpanAge is how long ago a span may start when no shorter retention is set.
	defaultMaxSpanAge = 366 * 24 * time.Hour
	// maxFutureStartSkew is how far ahead of the writer's clock a span may start. A partition of
	// a future day is not deleted by a TTL on start_time until after that day.
	maxFutureStartSkew = 24 * time.Hour
	// maxDaysPerBatch is how many distinct days, and so new parts, one insert may touch.
	maxDaysPerBatch = 8
)

type Writer struct {
	conn   driver.Conn
	layout AttributeLayout
	logger *zap.Logger
	maxAge time.Duration
	now    func() time.Time
}

// WriterOption configures a Writer.
type WriterOption func(*Writer)

// WithLogger sets the logger that reports the spans the writer drops.
func WithLogger(logger *zap.Logger) WriterOption {
	return func(w *Writer) {
		if logger != nil {
			w.logger = logger
		}
	}
}

// WithRetention drops spans that started longer than ttl ago, which a spans table with
// that TTL deletes anyway. Zero, or a ttl longer than the default window, keeps the
// default window.
func WithRetention(ttl time.Duration) WriterOption {
	return func(w *Writer) {
		if ttl > 0 && ttl < w.maxAge {
			w.maxAge = ttl
		}
	}
}

// NewWriter returns a new Writer instance that uses the given ClickHouse connection
// to write trace data into a spans table of the given attribute layout.
//
// The provided connection is used for writing traces.
// This connection should not have instrumentation enabled to avoid recursively generating traces.
func NewWriter(conn driver.Conn, layout AttributeLayout, opts ...WriterOption) *Writer {
	w := &Writer{
		conn:   conn,
		layout: layout,
		logger: zap.NewNop(),
		maxAge: defaultMaxSpanAge,
		now:    time.Now,
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// WriteTraces inserts the spans of td whose start time is within the accepted window and
// on one of the days the batch may touch, and drops the others. A span is dropped rather
// than the batch refused, so that one sender cannot discard the spans of every other
// sender batched with it.
func (w *Writer) WriteTraces(ctx context.Context, td ptrace.Traces) error {
	window := w.startTimeWindow(td)
	batch, err := w.conn.PrepareBatch(ctx, w.layout.insertSpanSQL())
	if err != nil {
		return fmt.Errorf("failed to prepare batch: %w", err)
	}
	defer batch.Close()
	dropped := 0
	for _, rs := range td.ResourceSpans().All() {
		for _, ss := range rs.ScopeSpans().All() {
			for _, span := range ss.Spans().All() {
				if !window.accepts(span.StartTimestamp().AsTime()) {
					dropped++
					continue
				}
				sr := dbmodel.ToRow(rs.Resource(), ss.Scope(), span)
				// The values follow the order of the columns in the insert statement.
				values := []any{
					sr.ID,
					sr.TraceID,
					sr.TraceState,
					sr.ParentSpanID,
					sr.Name,
					sr.Kind,
					sr.StartTime,
					sr.StatusCode,
					sr.StatusMessage,
					sr.Duration,
				}
				values = w.layout.bindAttributes(values, sr.Attributes)
				values = append(values, sr.EventNames, sr.EventTimestamps)
				values = w.layout.bindAttributes2D(values, sr.EventAttributes)
				values = append(values, sr.LinkTraceIDs, sr.LinkSpanIDs, sr.LinkTraceStates)
				values = w.layout.bindAttributes2D(values, sr.LinkAttributes)
				values = append(values, sr.ServiceName)
				values = w.layout.bindAttributes(values, sr.ResourceAttributes)
				values = append(values, sr.ScopeName, sr.ScopeVersion)
				values = w.layout.bindAttributes(values, sr.ScopeAttributes)
				if err = batch.Append(values...); err != nil {
					return fmt.Errorf("failed to append span to batch: %w", err)
				}
			}
		}
	}
	if dropped > 0 {
		w.logger.Warn("Dropped spans whose start time is outside the accepted window or on too many distinct days",
			zap.Int("dropped", dropped),
			zap.Time("earliest", window.earliest),
			zap.Time("latest", window.latest),
			zap.Int("max_days_per_batch", maxDaysPerBatch),
		)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("failed to send batch: %w", err)
	}
	return nil
}

// startTimeWindow is the set of span start times one batch inserts.
type startTimeWindow struct {
	earliest time.Time
	latest   time.Time
	days     map[int64]struct{}
}

func (s startTimeWindow) accepts(start time.Time) bool {
	if start.Before(s.earliest) || start.After(s.latest) {
		return false
	}
	_, ok := s.days[utcDay(start)]
	return ok
}

// startTimeWindow returns the window of td: the start times between maxAge ago and
// maxFutureStartSkew ahead, on at most maxDaysPerBatch of the days td covers. The days kept
// are those nearest to today, where the spans of live traffic start.
func (w *Writer) startTimeWindow(td ptrace.Traces) startTimeWindow {
	now := w.now()
	window := startTimeWindow{
		earliest: now.Add(-w.maxAge),
		latest:   now.Add(maxFutureStartSkew),
		days:     map[int64]struct{}{},
	}
	for _, span := range jptrace.SpanIter(td) {
		start := span.StartTimestamp().AsTime()
		if start.Before(window.earliest) || start.After(window.latest) {
			continue
		}
		window.days[utcDay(start)] = struct{}{}
	}
	if len(window.days) <= maxDaysPerBatch {
		return window
	}
	today := utcDay(now)
	days := slices.SortedFunc(maps.Keys(window.days), func(a, b int64) int {
		return cmp.Or(cmp.Compare(dayDistance(a, today), dayDistance(b, today)), cmp.Compare(b, a))
	})
	for _, day := range days[maxDaysPerBatch:] {
		delete(window.days, day)
	}
	return window
}

func utcDay(t time.Time) int64 {
	return t.Unix() / int64(24*time.Hour/time.Second)
}

func dayDistance(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}
