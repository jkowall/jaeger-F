// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// spanFields holds the built-in span fields NormalizeSpanOrder admits, read the way
// appendSortValue encodes them, so that comparing two spanFields with compareFields agrees with
// comparing the two spans' sorting keys.
type spanFields struct {
	start    int64
	duration int64
	traceID  pcommon.TraceID
	spanID   pcommon.SpanID
}

func readSpanFields(span ptrace.Span) spanFields {
	return spanFields{
		start:    int64(span.StartTimestamp()), //nolint:gosec // G115: appendSortValue reads it the same way.
		duration: span.EndTimestamp().AsTime().Sub(span.StartTimestamp().AsTime()).Nanoseconds(),
		traceID:  span.TraceID(),
		spanID:   span.SpanID(),
	}
}

type spanField uint8

const (
	fieldStartTime spanField = iota
	fieldDuration
	fieldTraceID
	fieldSpanID
)

type fieldTerm struct {
	field      spanField
	descending bool
}

// fieldOrderOf returns order as terms over spanFields, and false if a term orders by anything
// else.
func fieldOrderOf(order []tracestore.SpanSortOrder) ([]fieldTerm, bool) {
	terms := make([]fieldTerm, len(order))
	for i, term := range order {
		ref, ok := term.Expression.(*expression.FieldRef)
		if !ok || ref.Level != expression.LevelSpan {
			return nil, false
		}
		switch ref.Name {
		case expression.SpanFieldStartTime:
			terms[i].field = fieldStartTime
		case expression.SpanFieldDuration:
			terms[i].field = fieldDuration
		case expression.SpanFieldTraceID:
			terms[i].field = fieldTraceID
		case expression.SpanFieldSpanID:
			terms[i].field = fieldSpanID
		default:
			return nil, false
		}
		terms[i].descending = term.Direction == tracestore.SortDescending
	}
	return terms, true
}

// compareFields orders a and b as compareSortingKeys orders their sorting keys. An ID's key is
// its lowercase hex, or empty for the all-zero ID, which orders IDs as their bytes do.
func compareFields(order []fieldTerm, a, b *spanFields) int {
	for _, term := range order {
		var c int
		switch term.field {
		case fieldStartTime:
			c = cmp.Compare(a.start, b.start)
		case fieldDuration:
			c = cmp.Compare(a.duration, b.duration)
		case fieldTraceID:
			c = bytes.Compare(a.traceID[:], b.traceID[:])
		default: // fieldSpanID
			c = bytes.Compare(a.spanID[:], b.spanID[:])
		}
		if term.descending {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// decodeSpanFields reads the cursor's key back into spanFields. It returns false for a key that
// is not exactly what appendSortValue writes for some span, which a page token this store did not
// return can carry.
func decodeSpanFields(key sortingKey, order []fieldTerm) (spanFields, bool) {
	var f spanFields
	if len(key) != len(order) {
		return f, false
	}
	for i, term := range order {
		ok := false
		switch term.field {
		case fieldStartTime:
			f.start, ok = decodeSortInt(key[i])
		case fieldDuration:
			f.duration, ok = decodeSortInt(key[i])
		case fieldTraceID:
			ok = decodeSortID(key[i], f.traceID[:])
		default: // fieldSpanID
			ok = decodeSortID(key[i], f.spanID[:])
		}
		if !ok {
			return f, false
		}
	}
	return f, true
}

func decodeSortInt(raw []byte) (int64, bool) {
	if len(raw) != 9 || raw[0] != byte(kindInt) {
		return 0, false
	}
	return int64(binary.BigEndian.Uint64(raw[1:]) ^ (1 << 63)), true //nolint:gosec // G115: This bit cast undoes appendSortInt.
}

func decodeSortID(raw []byte, id []byte) bool {
	if len(raw) == 0 || raw[0] != byte(kindString) {
		return false
	}
	if len(raw) > 1 {
		if len(raw) != 1+2*len(id) {
			return false
		}
		if _, err := hex.Decode(id, raw[1:]); err != nil {
			return false
		}
	}
	// Only lowercase hex of a nonzero ID, or nothing for the zero ID, is what appendSortID writes.
	var buf [maxSortValueSize]byte
	return bytes.Equal(appendSortID(buf[:0], id, isZero(id)), raw)
}

func isZero(id []byte) bool {
	for _, b := range id {
		if b != 0 {
			return false
		}
	}
	return true
}

// spanBounds holds, for one trace, the least and the greatest value of each of its spans'
// spanFields. A span search that cannot use the span index compares them with its time range,
// its cursor and its page to pass over a trace none of whose spans can be on the page, without
// reading the trace's spans.
type spanBounds struct {
	least, greatest spanFields
	set             bool
}

func (b *spanBounds) add(span ptrace.Span) {
	f := readSpanFields(span)
	b.merge(spanBounds{least: f, greatest: f, set: true})
}

func (b *spanBounds) merge(o spanBounds) {
	if !o.set {
		return
	}
	if !b.set {
		*b = o
		return
	}
	b.least.start = min(b.least.start, o.least.start)
	b.greatest.start = max(b.greatest.start, o.greatest.start)
	b.least.duration = min(b.least.duration, o.least.duration)
	b.greatest.duration = max(b.greatest.duration, o.greatest.duration)
	// The trace ID needs no merging: every span of a stored trace carries the trace's ID.
	if bytes.Compare(o.least.spanID[:], b.least.spanID[:]) < 0 {
		b.least.spanID = o.least.spanID
	}
	if bytes.Compare(o.greatest.spanID[:], b.greatest.spanID[:]) > 0 {
		b.greatest.spanID = o.greatest.spanID
	}
}

// startsWithin reports whether a span of the trace can start within [startTimeMin, startTimeMax],
// as spanStartsWithin decides it; a zero bound is unbounded.
func (b *spanBounds) startsWithin(startTimeMin, startTimeMax time.Time) bool {
	if !b.set {
		return false
	}
	if !startTimeMin.IsZero() && time.Unix(0, b.greatest.start).Before(startTimeMin) {
		return false
	}
	if !startTimeMax.IsZero() && time.Unix(0, b.least.start).After(startTimeMax) {
		return false
	}
	return true
}

// first returns the fields of a span that sorts, in order, no later than any span of the trace:
// each field takes the bound that sorts first. Each of the trace's spans is at least as late in
// every term, so it is at least as late in order. last is the converse.
func (b *spanBounds) first(order []fieldTerm) spanFields {
	return b.pick(order, false)
}

func (b *spanBounds) last(order []fieldTerm) spanFields {
	return b.pick(order, true)
}

func (b *spanBounds) pick(order []fieldTerm, last bool) spanFields {
	f := b.least
	for _, term := range order {
		if term.descending == last {
			continue
		}
		switch term.field {
		case fieldStartTime:
			f.start = b.greatest.start
		case fieldDuration:
			f.duration = b.greatest.duration
		case fieldTraceID:
			f.traceID = b.greatest.traceID
		default: // fieldSpanID
			f.spanID = b.greatest.spanID
		}
	}
	return f
}
