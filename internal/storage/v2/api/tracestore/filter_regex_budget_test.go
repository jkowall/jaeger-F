// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
)

// expandingRepeat is a short RE2 pattern. syntax.Parse accepts it, and Go's
// regexp compiler then unrolls the counted repetition into a program tens of
// megabytes larger than the text. Filter validation must refuse it before any
// store compiles it.
func expandingRepeat() string {
	return "(?:" + strings.Repeat("a", 100) + "){1000}"
}

// slowMatchRepeat is a short RE2 pattern whose match scans a long value while
// the memory store holds its tenant read lock. Validation must refuse it, or
// the store must not keep that lock for the match.
func slowMatchRepeat() string {
	return "(?:a?){1,1000}b"
}

func nestedNameRegex(pattern string) *expression.Call {
	var b builder.Predicate
	return b.And(b.Span().Name.Exists(), b.Span().Name.Matches(pattern))
}

// regexRefusalBudget is the memory a refusal may allocate. regexp.Compile of
// expandingRepeat allocates tens of megabytes, so a check that compiles first
// and refuses afterwards still fails.
const regexRefusalBudget = 4 << 20

func requireRegexRefused(t *testing.T, err error, elapsed time.Duration, alloc uint64) {
	t.Helper()
	if err == nil || !errors.Is(err, ErrFilterInvalid) || alloc > regexRefusalBudget || elapsed > 200*time.Millisecond {
		t.Fatalf("regex must be refused as an invalid filter before a large compile: err=%v alloc=%d elapsed=%s", err, alloc, elapsed)
	}
}

func TestValidateFilter_RejectsExpandingRegexp(t *testing.T) {
	for _, pattern := range []string{expandingRepeat(), slowMatchRepeat()} {
		t.Run(pattern, func(t *testing.T) {
			filter := nestedNameRegex(pattern)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			start := time.Now()
			err := ValidateFilter(filter)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			requireRegexRefused(t, err, elapsed, after.TotalAlloc-before.TotalAlloc)
		})
	}
}

func TestFinalizeFilter_RejectsExpandingRegexp(t *testing.T) {
	filter := nestedNameRegex(expandingRepeat())
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	_, err := FinalizeFilter(filter)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	requireRegexRefused(t, err, elapsed, after.TotalAlloc-before.TotalAlloc)
}

func TestValidateFilter_AcceptsOrdinaryRegexp(t *testing.T) {
	err := ValidateFilter(nestedNameRegex(`^GET /api/v[0-9]+/.*$`))
	require.NoError(t, err)
}
