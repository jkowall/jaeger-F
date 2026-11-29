// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"time"
)

// spanIndexBlockSize is how many entries a block of a spanIndex holds after a split. A block is
// split when it grows to twice this size, so inserting or removing an entry moves at most that
// many entries.
const spanIndexBlockSize = 256

// spanIndex orders the spans a tenant holds by start time, so that a search ordered by start time
// can begin at its time range or its cursor and stop once its page is settled, rather than visit
// every span the tenant holds. The entries are kept in sorted blocks; every entry of a block sorts
// before every entry of the next one.
type spanIndex struct {
	blocks [][]spanEntry
}

// spanEntry locates one stored span: its start time, read as appendSortValue and spanStartsWithin
// read it, its trace's position in traces[], and its position within that trace. A stored trace
// only ever has resource spans appended to it, so the position stays valid until the trace is
// evicted. Entries sort by start time and then by position, so the spans of one trace that start
// at the same time sort in the order they were written.
type spanEntry struct {
	start    int64
	slot     int32
	resource int32
	scope    int32
	span     int32
}

func compareSpanEntries(a, b spanEntry) int {
	return cmp.Or(
		cmp.Compare(a.start, b.start),
		cmp.Compare(a.slot, b.slot),
		cmp.Compare(a.resource, b.resource),
		cmp.Compare(a.scope, b.scope),
		cmp.Compare(a.span, b.span),
	)
}

// blockFor returns the first block whose last entry does not sort before e, or len(x.blocks) when
// every entry sorts before it.
func (x *spanIndex) blockFor(e spanEntry) int {
	return sort.Search(len(x.blocks), func(i int) bool {
		b := x.blocks[i]
		return compareSpanEntries(b[len(b)-1], e) >= 0
	})
}

func (x *spanIndex) insert(e spanEntry) {
	if len(x.blocks) == 0 {
		x.blocks = append(x.blocks, []spanEntry{e})
		return
	}
	i := min(x.blockFor(e), len(x.blocks)-1)
	b := x.blocks[i]
	pos, _ := slices.BinarySearchFunc(b, e, compareSpanEntries)
	b = slices.Insert(b, pos, e)
	if len(b) < 2*spanIndexBlockSize {
		x.blocks[i] = b
		return
	}
	tail := slices.Clone(b[spanIndexBlockSize:])
	x.blocks[i] = b[:spanIndexBlockSize]
	x.blocks = slices.Insert(x.blocks, i+1, tail)
}

func (x *spanIndex) remove(e spanEntry) {
	i := x.blockFor(e)
	if i == len(x.blocks) {
		return
	}
	b := x.blocks[i]
	pos, found := slices.BinarySearchFunc(b, e, compareSpanEntries)
	if !found {
		return
	}
	b = slices.Delete(b, pos, pos+1)
	if len(b) == 0 {
		x.blocks = slices.Delete(x.blocks, i, i+1)
		return
	}
	x.blocks[i] = b
}

// ascend calls visit on each entry that starts at from or later, in order, until visit returns
// false.
func (x *spanIndex) ascend(from int64, visit func(spanEntry) bool) {
	i := sort.Search(len(x.blocks), func(i int) bool {
		b := x.blocks[i]
		return b[len(b)-1].start >= from
	})
	for ; i < len(x.blocks); i++ {
		b := x.blocks[i]
		j := sort.Search(len(b), func(j int) bool { return b[j].start >= from })
		for ; j < len(b); j++ {
			if !visit(b[j]) {
				return
			}
		}
	}
}

// descend calls visit on each entry that starts at from or earlier, latest start first, until
// visit returns false. The spans of one trace that start at the same time are still visited in the
// order they were written, as ascend visits them.
func (x *spanIndex) descend(from int64, visit func(spanEntry) bool) {
	var buf [8]spanEntry
	run := buf[:0]
	flush := func() bool {
		for k := len(run) - 1; k >= 0; k-- {
			if !visit(run[k]) {
				return false
			}
		}
		run = run[:0]
		return true
	}
	i := sort.Search(len(x.blocks), func(i int) bool {
		b := x.blocks[i]
		return b[len(b)-1].start > from
	})
	for i = min(i, len(x.blocks)-1); i >= 0; i-- {
		b := x.blocks[i]
		j := sort.Search(len(b), func(j int) bool { return b[j].start > from })
		for j--; j >= 0; j-- {
			if len(run) > 0 && (run[0].start != b[j].start || run[0].slot != b[j].slot) && !flush() {
				return
			}
			run = append(run, b[j])
		}
	}
	flush()
}

// startRange returns the least and the greatest start, in the nanoseconds a spanEntry holds, of a
// span that spanStartsWithin accepts for [startTimeMin, startTimeMax], where a zero bound is
// unbounded. ok is false when no span can start within the range.
func startRange(startTimeMin, startTimeMax time.Time) (leastNs, greatestNs int64, ok bool) {
	earliest, latest := time.Unix(0, math.MinInt64), time.Unix(0, math.MaxInt64)
	leastNs, greatestNs = math.MinInt64, math.MaxInt64
	if !startTimeMin.IsZero() && startTimeMin.After(earliest) {
		if startTimeMin.After(latest) {
			return 0, 0, false
		}
		leastNs = startTimeMin.UnixNano()
	}
	if !startTimeMax.IsZero() && startTimeMax.Before(latest) {
		if startTimeMax.Before(earliest) {
			return 0, 0, false
		}
		greatestNs = startTimeMax.UnixNano()
	}
	return leastNs, greatestNs, leastNs <= greatestNs
}
