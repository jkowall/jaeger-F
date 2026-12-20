// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import "strings"

const (
	escapeChar         = '\\'
	fallbackEscapeChar = '~'
)

// DotReplacer turns a tag key into the name of the object field it is stored
// under, and back. A dot in a field name reads as a step into a subobject, so
// each dot of the key is written as the configured replacement.
//
// The mapping has to be injective, or two keys would share one field: a key
// already spelling the replacement where another key has a dot would be stored,
// read, and searched as that other key. So the first byte of the replacement,
// which starts every replaced dot, is escaped wherever the key itself holds
// it, and so is the escape character. A key holding neither is stored as it
// always was.
type DotReplacer struct {
	tagDotReplacement string
	escape            byte
}

// NewDotReplacer returns an instance of DotReplacer
func NewDotReplacer(tagDotReplacement string) DotReplacer {
	escape := byte(escapeChar)
	if tagDotReplacement != "" && tagDotReplacement[0] == escape {
		escape = fallbackEscapeChar
	}
	return DotReplacer{tagDotReplacement: tagDotReplacement, escape: escape}
}

// canReplace reports whether a dot can be written in a field name at all. An
// empty replacement would drop it and one holding a dot would keep it.
func (dm DotReplacer) canReplace() bool {
	return dm.tagDotReplacement != "" && !strings.Contains(dm.tagDotReplacement, ".")
}

// ReplaceDot returns the field name that stores the tag key k, and false when
// k has a dot that the configured replacement cannot stand for. Such a key
// has no field of its own and has to stay in the nested tags.
func (dm DotReplacer) ReplaceDot(k string) (string, bool) {
	if !dm.canReplace() {
		if strings.Contains(k, ".") {
			return "", false
		}
		return k, true
	}
	lead := dm.tagDotReplacement[0]
	var b strings.Builder
	b.Grow(len(k))
	for i := 0; i < len(k); i++ {
		switch c := k[i]; c {
		case '.':
			b.WriteString(dm.tagDotReplacement)
		case lead, dm.escape:
			b.WriteByte(dm.escape)
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// ReplaceDotReplacement returns the tag key stored under the field name k. It
// reverses ReplaceDot.
func (dm DotReplacer) ReplaceDotReplacement(k string) string {
	if !dm.canReplace() {
		return k
	}
	lead := dm.tagDotReplacement[0]
	var b strings.Builder
	b.Grow(len(k))
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c == dm.escape && i+1 < len(k) && (k[i+1] == lead || k[i+1] == dm.escape):
			b.WriteByte(k[i+1])
			i++
		case c == lead && strings.HasPrefix(k[i:], dm.tagDotReplacement):
			b.WriteByte('.')
			i += len(dm.tagDotReplacement) - 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
