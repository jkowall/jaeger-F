// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package converter

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReinterpret(t *testing.T) {
	tests := []struct {
		name     string
		signed   int64
		unsigned uint64
	}{
		{name: "zero", signed: 0, unsigned: 0},
		{name: "one", signed: 1, unsigned: 1},
		{name: "max int64", signed: math.MaxInt64, unsigned: 0x7fffffffffffffff},
		{name: "min int64 is the sign bit alone", signed: math.MinInt64, unsigned: 0x8000000000000000},
		{name: "minus one is all bits set", signed: -1, unsigned: math.MaxUint64},
		{name: "negative with a mixed pattern", signed: -0x0123456789abcdef, unsigned: 0xfedcba9876543211},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.unsigned, ReinterpretAsUint64(tc.signed))
			assert.Equal(t, tc.signed, ReinterpretAsInt64(tc.unsigned))
		})
	}
}
