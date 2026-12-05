// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dbmodel

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/telemetry/otelsemconv"
)

func TestToRow(t *testing.T) {
	now := time.Now().UTC()
	duration := 2 * time.Second

	rs := createTestResource()
	sc := createTestScope()
	span := createTestSpan(now, duration)

	expected := createTestSpanRow(t, now, duration)

	row := ToRow(rs, sc, span)
	require.Equal(t, expected, row)
}

func TestToRowTruncatesLongNames(t *testing.T) {
	longName := strings.Repeat("a", maxNameBytes+100)
	resource := pcommon.NewResource()
	resource.Attributes().PutStr(otelsemconv.ServiceNameKey, longName)
	span := ptrace.NewSpan()
	span.SetName(longName)

	row := ToRow(resource, pcommon.NewInstrumentationScope(), span)

	require.Equal(t, longName[:maxNameBytes], row.ServiceName)
	require.Equal(t, longName[:maxNameBytes], row.Name)
	require.Equal(t, []string{longName}, row.ResourceAttributes.StrValues, "resource attributes keep the full service name")
}

func TestTruncateName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "short name is unchanged",
			input:    "frontend",
			expected: "frontend",
		},
		{
			name:     "name at the limit is unchanged",
			input:    strings.Repeat("a", maxNameBytes),
			expected: strings.Repeat("a", maxNameBytes),
		},
		{
			name:     "long name is cut at the limit",
			input:    strings.Repeat("a", maxNameBytes+1),
			expected: strings.Repeat("a", maxNameBytes),
		},
		{
			name:     "multi-byte rune across the limit is dropped whole",
			input:    strings.Repeat("a", maxNameBytes-1) + "é",
			expected: strings.Repeat("a", maxNameBytes-1),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := truncateName(test.input)
			require.Equal(t, test.expected, got)
			require.True(t, utf8.ValidString(got))
		})
	}
}
