// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	builder "github.com/jaegertracing/jaeger/internal/expression"
)

// The filter boundary is the last check before a pattern is lowered into a storage query.
// Lucene's regexp compiler (the one Elasticsearch 8.19.0 ships as lucene-core 9.12.2, and
// Elasticsearch 9.5.3 ships as lucene-core 10.5.1) spends its default determinize budget on a
// short counted repeat: (a*){1000} is legal RE2 and takes hundreds of milliseconds to compile,
// and the legacy tag path can hand Lucene (a*){10000}, which takes many seconds. These limits
// are what a pattern must satisfy before that lowering:
//
//   - at most 256 bytes
//   - at most one quantifier on any path from the root (a star, plus, question mark, or repeat
//     whose operand contains another of those is rejected)
//   - an OpRepeat whose min or whose finite max is greater than 32 is rejected
func TestFinalizeFilterRejectsExpensivePatterns(t *testing.T) {
	var p builder.Predicate
	for _, pattern := range []string{
		"(a*)*",
		"(?:a*)*",
		"(a*){1000}",
		"(a*){1000,}",
		"(a?){40}",
		strings.Repeat("a", 257),
	} {
		t.Run(pattern, func(t *testing.T) {
			_, err := FinalizeFilter(p.Attr("http.url").Matches(pattern))
			require.ErrorIs(t, err, ErrFilterInvalid)
		})
	}
}

func TestFinalizeFilterAllowsOrdinaryPatterns(t *testing.T) {
	var p builder.Predicate
	for _, pattern := range []string{
		"GET",
		"GET.*",
		"^GET$",
		"(ab)+",
		"x{2,5}",
		"[a-z]+",
		strings.Repeat("a", 256),
	} {
		t.Run(pattern, func(t *testing.T) {
			_, err := FinalizeFilter(p.Attr("http.url").Matches(pattern))
			require.NoError(t, err)
		})
	}
}
