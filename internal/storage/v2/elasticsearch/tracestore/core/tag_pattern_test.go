// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

func TestCheckTagPatternCostAllows(t *testing.T) {
	for _, value := range []string{
		"",
		"spook",
		"spo.*",
		`spo\*`,
		"(ab)+",
		"x{2,5}",
		"x{32}",
		"x{007}",
		"x{2,}",
		"[a-z]+",
		"[]*]+",
		`[\]]+`,
		"[^a]*",
		"a|b*|c+",
		"()",
		`"(a*)*"+`,
		`{"status":200}`,
		"*a",
		strings.Repeat("a", 1000),
		strings.Repeat("a.", 500),
		"a*" + strings.Repeat("b", tracestore.MaxPatternBytes-2),
		// Lucene cannot parse these, so they cost it nothing and are left for it to refuse.
		"a{",
		"a{x}",
		"a{2",
		`"(a*)*`,
		"[(a*)*",
		"a)(a*)*",
		`a\`,
	} {
		t.Run(value, func(t *testing.T) {
			require.NoError(t, checkTagPatternCost(value))
		})
	}
}

func TestCheckTagPatternCostRefuses(t *testing.T) {
	for _, value := range []string{
		"(a*){10000}",
		"(a*){1000}",
		"(a*)*",
		"((a*))*",
		"(a|b*)+",
		"a**",
		"a*+",
		"a{2}{3}",
		"(a{2}){3}",
		"a{33}",
		"a{0,33}",
		"a{33,}",
		"a{99999999999999999999}",
		"*{2}",
		"a*" + strings.Repeat("b", tracestore.MaxPatternBytes-1),
		"(a)" + strings.Repeat("b", tracestore.MaxPatternBytes),
	} {
		t.Run(value, func(t *testing.T) {
			err := checkTagPatternCost(value)
			require.ErrorIs(t, err, ErrTagPatternTooComplex)
			require.ErrorIs(t, err, tracestore.ErrInvalidQuery)
		})
	}
}

// A tag value reaches the cluster as a regexp no RE2 parse has seen, so the reader refuses an
// expensive one before any search is sent, for every read that searches by tags.
func TestReaderRefusesExpensiveTagValue(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
		query := dbmodel.TraceQueryParameters{
			Tags:         map[string]string{"http.url": "(a*){10000}"},
			StartTimeMin: start,
			StartTimeMax: start.Add(time.Hour),
		}
		_, err := r.reader.FindTraceIDs(context.Background(), query)
		require.ErrorIs(t, err, ErrTagPatternTooComplex)
		_, err = r.reader.FindTraces(context.Background(), query)
		require.ErrorIs(t, err, ErrTagPatternTooComplex)
		_, err = r.reader.FindTraceSummaries(context.Background(), query)
		require.ErrorIs(t, err, ErrTagPatternTooComplex)
		r.searcher.AssertNotCalled(t, "Search", mock.Anything, mock.Anything, mock.Anything)
	})
}

func TestIsPatternTooComplexError(t *testing.T) {
	respErr := func(body string) error {
		return esclient.ResponseError{Err: errors.New("request failed"), StatusCode: 400, Body: []byte(body)}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "root cause type",
			err:  respErr(`{"error":{"root_cause":[{"type":"too_complex_to_determinize_exception","reason":"x"}],"type":"search_phase_execution_exception","reason":"all shards failed"}}`),
			want: true,
		},
		{
			name: "shard failure reason",
			err: respErr(`{"error":{"type":"search_phase_execution_exception","reason":"all shards failed","failed_shards":[` +
				`{"shard":0,"reason":{"type":"query_shard_exception","reason":"Determinizing automaton with 12 states and 30 transitions would require more than 100 effort."}}]}}`),
			want: true,
		},
		{
			name: "wrapped in another error",
			err:  errors.Join(errors.New("context"), respErr(`{"error":{"caused_by":{"type":"too_complex_to_determinize_exception"}}}`)),
			want: true,
		},
		{
			name: "other refusal",
			err:  respErr(`{"error":{"root_cause":[{"type":"illegal_argument_exception","reason":"Determinizing is not the point here"}]}}`),
		},
		{
			name: "no error object",
			err:  respErr(`{"status":500}`),
		},
		{
			name: "body is not JSON",
			err:  respErr(`Determinizing (a*) would require more than 100 effort.`),
		},
		{
			name: "error is not an object",
			err:  respErr(`{"error":"Determinizing"}`),
		},
		{
			name: "no body",
			err:  esclient.ResponseError{Err: errors.New("request failed"), StatusCode: 500},
		},
		{
			name: "not a response error",
			err:  errors.New(`{"error":{"type":"too_complex_to_determinize_exception"}}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isPatternTooComplexError(tc.err))
		})
	}
}

func TestFindSpansAnswersOverBudgetPatternAsInvalidFilter(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		mockSearchService(r).Return(nil, esclient.ResponseError{
			Err:        errors.New("request failed"),
			StatusCode: 400,
			Body:       []byte(`{"error":{"root_cause":[{"type":"too_complex_to_determinize_exception","reason":"Determinizing (a*) would require more than 100 effort."}]}}`),
		})
		_, err := r.reader.FindSpans(context.Background(), spanSearchQuery())
		require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
		require.ErrorIs(t, err, errPatternTooComplex)
	})
}
