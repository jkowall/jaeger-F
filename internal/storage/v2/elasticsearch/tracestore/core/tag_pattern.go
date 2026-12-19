// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// ErrTagPatternTooComplex is returned for a tag value that, read as the regexp the reader sends
// it as, would cost the cluster more to compile than the filter boundary lets a pattern cost.
var ErrTagPatternTooComplex = tracestore.InvalidQuery("tag value is too complex to search as a regular expression")

// checkTagPatternCost holds a tag value to the cost tracestore.CheckPatternCost holds a filter's
// pattern to. The determinize budget does not cover this on its own: Lucene builds every copy of
// a counted repeat before it determinizes, and from Lucene 10 it does so with no limit at all.
//
// A tag value is sent as written, in Lucene's dialect with flags NONE, so it is read here the way
// Lucene's parser reads it rather than as RE2. Lucene parses the whole value before it builds
// anything, so a value it cannot parse costs it nothing and is let through for it to refuse. A
// value with no quantifier and no group compiles to an automaton no larger than itself, so it is
// not held to the length limit, and a search for a long literal value still works.
func checkTagPatternCost(value string) error {
	refuse := func(why string) error {
		return fmt.Errorf("%w: %s", ErrTagPatternTooComplex, why)
	}
	// repeatedIn[d] records whether the group open at depth d holds a quantifier; repeatedIn[0]
	// is the whole value. hasOperand says whether a quantifier here would apply to an atom, and
	// operandRepeated whether that atom already holds a quantifier.
	repeatedIn := []bool{false}
	hasOperand, operandRepeated := false, false
	structured := false
	atom := func(repeated bool) { hasOperand, operandRepeated = true, repeated }
	quantify := func() error {
		if hasOperand && operandRepeated {
			return refuse("a quantifier cannot apply to a part of the pattern that already repeats")
		}
		structured = true
		repeatedIn[len(repeatedIn)-1] = true
		atom(true)
		return nil
	}
	for i := 0; i < len(value); {
		switch value[i] {
		case '\\':
			_, size := utf8.DecodeRuneInString(value[i+1:])
			i += 1 + size
			atom(false)
		case '"':
			end := strings.IndexByte(value[i+1:], '"')
			if end < 0 {
				return nil
			}
			i += end + 2
			atom(false)
		case '[':
			end, ok := luceneClassEnd(value, i)
			if !ok {
				return nil
			}
			i = end
			atom(false)
		case '(':
			structured = true
			repeatedIn = append(repeatedIn, false)
			hasOperand = false
			i++
		case ')':
			if len(repeatedIn) == 1 {
				return nil
			}
			inner := repeatedIn[len(repeatedIn)-1]
			repeatedIn = repeatedIn[:len(repeatedIn)-1]
			repeatedIn[len(repeatedIn)-1] = repeatedIn[len(repeatedIn)-1] || inner
			atom(inner)
			i++
		case '|':
			hasOperand = false
			i++
		case '?', '*', '+':
			// Lucene reads one of these with nothing before it as a character; it is counted as
			// a quantifier here, which can only refuse more.
			if err := quantify(); err != nil {
				return err
			}
			i++
		case '{':
			largest, end, ok := luceneRepeatBounds(value, i)
			if !ok {
				if hasOperand {
					return nil
				}
				atom(false)
				i++
				continue
			}
			if largest > tracestore.MaxPatternRepeat {
				return refuse(fmt.Sprintf("a counted repeat names at most %d", tracestore.MaxPatternRepeat))
			}
			if err := quantify(); err != nil {
				return err
			}
			i = end
		default:
			_, size := utf8.DecodeRuneInString(value[i:])
			i += size
			atom(false)
		}
	}
	if structured && len(value) > tracestore.MaxPatternBytes {
		return refuse(fmt.Sprintf("a value with a quantifier or a group is at most %d bytes", tracestore.MaxPatternBytes))
	}
	return nil
}

// luceneClassEnd returns the index just past the character class opening at start. Lucene
// reads at least one member, even a ']', before it looks for the closing bracket.
func luceneClassEnd(value string, start int) (int, bool) {
	i := start + 1
	if i < len(value) && value[i] == '^' {
		i++
	}
	for first := true; i < len(value); first = false {
		switch {
		case value[i] == ']' && !first:
			return i + 1, true
		case value[i] == '\\':
			i += 2
		default:
			i++
		}
	}
	return 0, false
}

// luceneRepeatBounds reads the counted repeat {n}, {n,} or {n,m} opening at start, and returns the
// larger of the counts it names and the index just past it.
func luceneRepeatBounds(value string, start int) (largest, end int, ok bool) {
	lo, i := luceneCount(value, start+1)
	if lo < 0 {
		return 0, 0, false
	}
	hi := lo
	if i < len(value) && value[i] == ',' {
		hi, i = luceneCount(value, i+1)
	}
	if i >= len(value) || value[i] != '}' {
		return 0, 0, false
	}
	return max(lo, hi), i + 1, true
}

// luceneCount reads the decimal count starting at start and returns it, or -1 when there is none,
// with the index just past it. A count above MaxPatternRepeat is returned as one more than that
// limit, so a count too large for an int cannot overflow.
func luceneCount(value string, start int) (count, end int) {
	end = start
	for ; end < len(value) && value[end] >= '0' && value[end] <= '9'; end++ {
		if count <= tracestore.MaxPatternRepeat {
			count = count*10 + int(value[end]-'0')
		}
	}
	if end == start {
		return -1, start
	}
	return min(count, tracestore.MaxPatternRepeat+1), end
}
