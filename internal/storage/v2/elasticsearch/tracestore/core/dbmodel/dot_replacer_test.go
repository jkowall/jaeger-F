// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDotReplacement(t *testing.T) {
	converter := NewDotReplacer("#")
	k := "foo.foo"
	field, ok := converter.ReplaceDot(k)
	require.True(t, ok)
	assert.Equal(t, "foo#foo", field)
	assert.Equal(t, k, converter.ReplaceDotReplacement(field))
}

func TestDotReplacerFieldNames(t *testing.T) {
	tests := []struct {
		replacement string
		key         string
		field       string
	}{
		{replacement: "@", key: "http.method", field: "http@method"},
		{replacement: "@", key: "http@method", field: `http\@method`},
		{replacement: "@", key: `http\method`, field: `http\\method`},
		{replacement: "@", key: `a.\@`, field: `a@\\\@`},
		{replacement: "__", key: "a.b_c", field: `a__b\_c`},
		{replacement: `\`, key: "a.b~c", field: `a\b~~c`},
		{replacement: `\`, key: `a\b`, field: `a~\b`},
		{replacement: "@!", key: "a.@", field: `a@!\@`},
	}
	for _, test := range tests {
		t.Run(test.replacement+" "+test.key, func(t *testing.T) {
			converter := NewDotReplacer(test.replacement)
			field, ok := converter.ReplaceDot(test.key)
			require.True(t, ok)
			assert.Equal(t, test.field, field)
			assert.Equal(t, test.key, converter.ReplaceDotReplacement(field))
		})
	}
}

// TestDotReplacerKeepsKeysApart gives every key of up to five characters, over the
// characters the replacements and escapes are made of, a field name of its own.
func TestDotReplacerKeepsKeysApart(t *testing.T) {
	keys := []string{""}
	for prev := keys; len(prev[0]) < 5; {
		var next []string
		for _, key := range prev {
			for _, c := range []string{".", "@", "!", `\`, "~", "a"} {
				next = append(next, key+c)
			}
		}
		keys = append(keys, next...)
		prev = next
	}
	for _, replacement := range []string{"@", "!", "@!", "@@", `\`, "~", "!a", "aa", "a@"} {
		t.Run(replacement, func(t *testing.T) {
			converter := NewDotReplacer(replacement)
			owners := map[string]string{}
			for _, key := range keys {
				field, ok := converter.ReplaceDot(key)
				require.True(t, ok)
				if owner, taken := owners[field]; taken {
					t.Fatalf("keys %q and %q share the field %q", owner, key, field)
				}
				owners[field] = key
				assert.Equal(t, key, converter.ReplaceDotReplacement(field))
			}
		})
	}
}

func TestDotReplacerWithoutUsableReplacement(t *testing.T) {
	for _, replacement := range []string{"", ".", "a.b"} {
		t.Run(replacement, func(t *testing.T) {
			converter := NewDotReplacer(replacement)
			_, ok := converter.ReplaceDot("http.method")
			assert.False(t, ok)

			field, ok := converter.ReplaceDot("httpmethod")
			require.True(t, ok)
			assert.Equal(t, "httpmethod", field)
			assert.Equal(t, "httpmethod", converter.ReplaceDotReplacement(field))
		})
	}
}

func TestDotReplacerReadsFieldsItDidNotWrite(t *testing.T) {
	converter := NewDotReplacer("@")
	assert.Equal(t, "int.int", converter.ReplaceDotReplacement("int.int"))
	assert.Equal(t, `a\b`, converter.ReplaceDotReplacement(`a\b`))
	assert.Equal(t, `a\`, converter.ReplaceDotReplacement(`a\`))

	multi := NewDotReplacer("@!")
	assert.Equal(t, "a@b", multi.ReplaceDotReplacement("a@b"))
}
