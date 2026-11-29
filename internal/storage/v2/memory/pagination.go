// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"slices"

	"go.opentelemetry.io/collector/pdata/pcommon"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// key is a sort key that a cursor can carry: sortingKey or traceKey.
type key interface {
	encode() []byte
}

// cursor is where a page ended: the key of its last element and how many elements with that key
// the pages so far have returned. A span stored twice shares its whole key with its copy, so
// the count is what lets the next page resume at the second copy rather than skip it (RFC 0016
// §6) while PageSize stays the bound on every page. Encoded, it is the cursor inside a page token.
type cursor[K key] struct {
	key  K
	seen uint32
}

// sortingKey holds one encoded value per ordering term, in query precedence order. Each value's
// byte order matches its ascending sort order, so comparing and encoding a key depends on how
// many terms the query has and never on which fields they name.
type sortingKey [][]byte

// traceKey sorts traces by the latest start time among their matching spans descending, then
// trace ID ascending (RFC 0014 §3.3).
type traceKey struct {
	startTime pcommon.Timestamp
	traceID   pcommon.TraceID
}

const traceKeySize = 8 + 16

// makeSortingKey resolves each ordering term's expression against the span the way the filter
// evaluator resolves an operand, so any field or attribute the evaluator knows can order spans,
// and encodes each value so that byte order is sort order.
func makeSortingKey(ctx filterCtx, order []tracestore.SpanSortOrder) sortingKey {
	return fillSortingKey(make(sortingKey, len(order)), make([][maxSortValueSize]byte, len(order)), ctx, order)
}

// fillSortingKey is makeSortingKey writing into key, with each term encoded into the matching
// buffer of values, so that a caller that reuses both ranks a span without allocating.
func fillSortingKey(key sortingKey, values [][maxSortValueSize]byte, ctx filterCtx, order []tracestore.SpanSortOrder) sortingKey {
	for i, expr := range order {
		key[i] = appendSortValue(values[i][:0], expr.Expression, ctx)
	}
	return key
}

// maxSortValueSize is the longest encoding of a built-in span field that NormalizeSpanOrder
// admits: the kind byte and a trace ID in hex.
const maxSortValueSize = 1 + 2*len(pcommon.TraceID{})

// appendSortValue appends to dst what encodeSortValue returns for the value expr resolves to.
// The built-in span fields NormalizeSpanOrder admits are encoded straight off the span, which
// takes no allocation when dst has maxSortValueSize bytes of room, so a search can rank every
// span it visits without allocating for each one.
func appendSortValue(dst []byte, expr expression.Expression, ctx filterCtx) []byte {
	if ref, ok := expr.(*expression.FieldRef); ok && ref.Level == expression.LevelSpan {
		span := ctx.span
		switch ref.Name {
		case expression.SpanFieldStartTime:
			return appendSortInt(dst, int64(span.StartTimestamp())) //nolint:gosec // G115: resolveSpanField reads it the same way.
		case expression.SpanFieldDuration:
			return appendSortInt(dst, span.EndTimestamp().AsTime().Sub(span.StartTimestamp().AsTime()).Nanoseconds())
		case expression.SpanFieldTraceID:
			id := span.TraceID()
			return appendSortID(dst, id[:], id.IsEmpty())
		case expression.SpanFieldSpanID:
			id := span.SpanID()
			return appendSortID(dst, id[:], id.IsEmpty())
		}
	}
	return append(dst, encodeSortValue(resolveOperand(expr, ctx))...)
}

func appendSortInt(dst []byte, n int64) []byte {
	return binary.BigEndian.AppendUint64(append(dst, byte(kindInt)), uint64(n)^(1<<63)) //nolint:gosec // G115: This bit cast preserves the signed order.
}

// appendSortID encodes an ID as the string its String method returns: lowercase hex, or empty
// for an all-zero ID.
func appendSortID(dst []byte, id []byte, empty bool) []byte {
	dst = append(dst, byte(kindString))
	if empty {
		return dst
	}
	return hex.AppendEncode(dst, id)
}

// encodeSortValue encodes the first resolved value so that bytes.Compare orders encodings as the
// values themselves are ordered. The kind is the leading byte, so values of different kinds keep
// the fixed relative order evalKind declares, with a span that lacks the value first. Integers get
// their sign bit flipped; doubles get their sign bit flipped when positive and every bit flipped
// when negative, which is the standard order-preserving encoding of IEEE 754 floats; strings are
// their own bytes; opaque values carry only their kind.
func encodeSortValue(values []evalValue) []byte {
	if len(values) == 0 {
		return []byte{byte(kindNone)}
	}
	v := values[0]
	tag := []byte{byte(v.kind)}
	switch v.kind {
	case kindBool:
		if v.boolean {
			return append(tag, 1)
		}
		return append(tag, 0)
	case kindInt:
		return appendSortInt(nil, v.numInt)
	case kindDouble:
		bits := math.Float64bits(v.num)
		if bits&(1<<63) != 0 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		return binary.BigEndian.AppendUint64(tag, bits)
	case kindString, kindUntyped:
		return append(tag, v.str...)
	default:
		return tag
	}
}

func compareSortingKeys(order []tracestore.SpanSortOrder) func(sortingKey, sortingKey) int {
	return func(a, b sortingKey) int {
		for i, term := range order {
			result := bytes.Compare(a[i], b[i])
			if term.Direction == tracestore.SortDescending {
				result = -result
			}
			if result != 0 {
				return result
			}
		}
		return 0
	}
}

func (k sortingKey) encode() []byte {
	var buf []byte
	for _, value := range k {
		buf = binary.AppendUvarint(buf, uint64(len(value)))
		buf = append(buf, value...)
	}
	return buf
}

func decodeSpanCursor(raw []byte, terms int) (cursor[sortingKey], error) {
	var key sortingKey
	for range terms {
		size, n := binary.Uvarint(raw)
		if n <= 0 {
			return cursor[sortingKey]{}, fmt.Errorf("%w: page token does not carry a span position", tracestore.ErrPaginationInvalid)
		}
		raw = raw[n:]
		if size > uint64(len(raw)) {
			return cursor[sortingKey]{}, fmt.Errorf("%w: page token does not carry a span position", tracestore.ErrPaginationInvalid)
		}
		key = append(key, raw[:size])
		raw = raw[size:]
	}
	if len(raw) != 4 {
		return cursor[sortingKey]{}, fmt.Errorf("%w: page token does not carry a span position", tracestore.ErrPaginationInvalid)
	}
	return cursor[sortingKey]{key: key, seen: binary.BigEndian.Uint32(raw)}, nil
}

func compareTraceKeys(a, b traceKey) int {
	if c := cmp.Compare(b.startTime, a.startTime); c != 0 {
		return c
	}
	return bytes.Compare(a.traceID[:], b.traceID[:])
}

func (k traceKey) encode() []byte {
	buf := make([]byte, 0, traceKeySize)
	buf = binary.BigEndian.AppendUint64(buf, uint64(k.startTime))
	return append(buf, k.traceID[:]...)
}

func decodeTraceKey(raw []byte) traceKey {
	var k traceKey
	k.startTime = pcommon.Timestamp(binary.BigEndian.Uint64(raw))
	copy(k.traceID[:], raw[8:])
	return k
}

func decodeTraceCursor(raw []byte) (cursor[traceKey], error) {
	return decodeCursor(raw, traceKeySize, decodeTraceKey, "trace")
}

func (c cursor[K]) encode() []byte {
	return binary.BigEndian.AppendUint32(c.key.encode(), c.seen)
}

// decodeCursor reads a cursor whose key takes keySize bytes; what names the kind of key for the
// error a token of another shape gets.
func decodeCursor[K key](raw []byte, keySize int, decodeKey func([]byte) K, what string) (cursor[K], error) {
	if len(raw) != keySize+4 {
		return cursor[K]{}, fmt.Errorf("%w: page token does not carry a %s position", tracestore.ErrPaginationInvalid, what)
	}
	return cursor[K]{key: decodeKey(raw[:keySize]), seen: binary.BigEndian.Uint32(raw[keySize:])}, nil
}

// cursorOf decodes the cursor carried by the page token, or returns nil for an empty token. The
// token must have been returned for the same query.
func cursorOf[K key](token tracestore.PageToken, fingerprint []byte, decode func([]byte) (cursor[K], error)) (*cursor[K], error) {
	if token == "" {
		return nil, nil
	}
	raw, err := token.Cursor(fingerprint)
	if err != nil {
		return nil, err
	}
	c, err := decode(raw)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// pageSizeBound is the most elements one page keeps. A zero size, which a span query that reaches
// the reader without the query service can carry, and a size above tracestore.MaxPageSize both
// get MaxPageSize, as the query service would have given them, so that no caller can make a
// search keep a match for every span in the store.
func pageSizeBound(size uint32) uint32 {
	if size == 0 || size > tracestore.MaxPageSize {
		return tracestore.MaxPageSize
	}
	return size
}

// pageSelector cuts one page out of elements offered one at a time, in the order a search visits
// them: the elements that follow the cursor after (all elements when after is nil), at most size
// of them when size is positive, sorted by key with ties kept in visit order. It keeps no more
// than size elements however many it is offered, so a page costs memory and time in proportion
// to its size and not to the number of matches. A span stored twice shares its whole key with its
// copy, and visit order is what tells the copies apart, which the cursor's count relies on.
type pageSelector[T any, K key] struct {
	keyOf   func(T) K
	compare func(K, K) int
	after   *cursor[K]
	size    uint32

	// kept is a heap whose root is the kept element that sorts last, the first to give way.
	kept    []visited[T]
	offered uint64
	// skipped counts the copies of the cursor's key offered so far, up to after.seen.
	skipped uint32
	// more records that an element after the cursor was left off a full page.
	more bool
}

type visited[T any] struct {
	elem T
	seq  uint64
}

// offer considers elem for the page and returns an element the selector no longer refers to,
// which the caller may reuse: elem itself when the page does not keep it, the element elem
// displaced from a full page, or the zero value when the page kept elem and displaced nothing.
func (s *pageSelector[T, K]) offer(elem T) T {
	entry := visited[T]{elem: elem, seq: s.offered}
	s.offered++
	if s.after != nil {
		// Skip what sorts before the cursor, and the copies of the cursor's key that earlier pages
		// returned. If fewer copies remain than were returned, the skip stops at the next key.
		c := s.compare(s.keyOf(elem), s.after.key)
		if c < 0 {
			return elem
		}
		if c == 0 && s.skipped < s.after.seen {
			s.skipped++
			return elem
		}
	}
	if s.size == 0 || uint64(len(s.kept)) < uint64(s.size) {
		s.kept = append(s.kept, entry)
		s.siftUp(len(s.kept) - 1)
		var none T
		return none
	}
	s.more = true
	if s.order(entry, s.kept[0]) >= 0 {
		return elem
	}
	spare := s.kept[0].elem
	s.kept[0] = entry
	s.siftDown(0)
	return spare
}

// settled returns the kept element that sorts last once the page is full and an element after the
// cursor has been left off it. From then on, an element that sorts after the returned one changes
// neither the page nor its cursor, so a search may pass over whatever it knows sorts after it.
func (s *pageSelector[T, K]) settled() (T, bool) {
	if !s.more {
		var none T
		return none, false
	}
	return s.kept[0].elem, true
}

// page returns the kept elements in order. If elements after the cursor were left off the page,
// it also returns the next page's cursor: the key of the page's last element, and how many
// elements with that key have been returned so far.
func (s *pageSelector[T, K]) page() ([]T, *cursor[K]) {
	slices.SortFunc(s.kept, s.order)
	out := make([]T, len(s.kept))
	for i := range s.kept {
		out[i] = s.kept[i].elem
	}
	if !s.more {
		return out, nil
	}
	next := cursor[K]{key: s.keyOf(out[len(out)-1])}
	for i := len(out); i > 0 && s.compare(s.keyOf(out[i-1]), next.key) == 0; i-- {
		next.seen++
	}
	if s.after != nil && s.compare(next.key, s.after.key) == 0 {
		next.seen += s.after.seen
	}
	return out, &next
}

func (s *pageSelector[T, K]) order(a, b visited[T]) int {
	if c := s.compare(s.keyOf(a.elem), s.keyOf(b.elem)); c != 0 {
		return c
	}
	return cmp.Compare(a.seq, b.seq)
}

func (s *pageSelector[T, K]) siftUp(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if s.order(s.kept[parent], s.kept[i]) >= 0 {
			return
		}
		s.kept[parent], s.kept[i] = s.kept[i], s.kept[parent]
		i = parent
	}
}

func (s *pageSelector[T, K]) siftDown(i int) {
	for {
		last := i
		if left := 2*i + 1; left < len(s.kept) && s.order(s.kept[left], s.kept[last]) > 0 {
			last = left
		}
		if right := 2*i + 2; right < len(s.kept) && s.order(s.kept[right], s.kept[last]) > 0 {
			last = right
		}
		if last == i {
			return
		}
		s.kept[i], s.kept[last] = s.kept[last], s.kept[i]
		i = last
	}
}
