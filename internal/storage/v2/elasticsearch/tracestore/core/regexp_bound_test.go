// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	builder "github.com/jaegertracing/jaeger/internal/expression"
	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/indices"
	esquery "github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/elasticsearch/tracestore/core/dbmodel"
)

// maxDeterminizedStates is the largest automaton budget a regexp clause may ask the cluster
// for. Lucene's own default (Operations.DEFAULT_DETERMINIZE_WORK_LIMIT) is 10000, which is
// what Elasticsearch uses when the field is absent. A budget of 100 still compiles the
// ordinary patterns this reader emits (a literal wrapped in .* is a handful of states) and
// makes Lucene's repeat guard reject a counted star before it builds the chain.
const maxDeterminizedStates = 100

func TestRegexpClausesCarryDeterminizeBudget(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
		end := start.Add(time.Hour)
		var p builder.Predicate
		cases := []struct {
			name   string
			filter *expression.Call
		}{
			{name: "attribute", filter: p.Attr("http.url").Matches("GET")},
			{name: "span name", filter: p.Span().Name.Matches("(ab)+")},
			{name: "service", filter: p.Resource().Service.Matches("^cart$")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				q, err := r.reader.buildFindTraceIDsQuery(*traceQuery(start, end, tc.filter))
				require.NoError(t, err)
				requireBoundedRegexps(t, q)

				order, err := tracestore.EffectiveSpanOrder(nil)
				require.NoError(t, err)
				sort, err := r.reader.spanSort(order)
				require.NoError(t, err)
				req, err := r.reader.buildSpanSearchRequest(dbmodel.SpanQueryParameters{
					StartTimeMin: start,
					StartTimeMax: end,
					Filter:       tc.filter,
					PageSize:     10,
				}, sort, nil, 10)
				require.NoError(t, err)
				requireBoundedRegexps(t, req.Query)
			})
		}
	})
}

// A remote-storage client can hand this reader a filter the query service never finalized.
// The clause that leaves the reader still has to carry the budget, or the reader has to
// refuse the pattern itself.
func TestReaderBoundsUnfinalizedPattern(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
		end := start.Add(time.Hour)
		var p builder.Predicate
		for _, pattern := range []string{"(a*)*", "(a*){1000}", strings.Repeat("a", 300)} {
			t.Run(pattern, func(t *testing.T) {
				q, err := r.reader.buildFindTraceIDsQuery(*traceQuery(start, end, p.Attr("http.url").Matches(pattern)))
				if err != nil {
					require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
					return
				}
				requireBoundedRegexps(t, q)
			})
		}
	})
}

// Legacy attribute search never parses the value as RE2. It is placed in a regexp clause
// as written, so a counted repeat the filter boundary would refuse still reaches the cluster
// unless that clause carries the same budget.
func TestTagRegexpCarriesDeterminizeBudget(t *testing.T) {
	withSpanReader(t, func(r *spanReaderTest) {
		start := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
		end := start.Add(time.Hour)
		for _, value := range []string{"world", "(a*){10000}", ".*"} {
			t.Run(value, func(t *testing.T) {
				q, err := r.reader.buildFindTraceIDsQuery(dbmodel.TraceQueryParameters{
					Tags:         map[string]string{"http.url": value},
					StartTimeMin: start,
					StartTimeMax: end,
					SearchDepth:  20,
				})
				require.NoError(t, err)
				requireBoundedRegexps(t, q)
			})
		}
	})
}

// An over-budget regexp comes back from the cluster as a search failure whose reason is
// Lucene's TooComplexToDeterminizeException text. That is a rejected query, not a fault of
// the store: the caller must change the pattern, and a client that retries a 500 would
// send it again.
func TestOverBudgetRegexpIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"type":"search_phase_execution_exception","reason":"Determinizing (a*){1000} would require more than 100 effort."},"status":500}`))
	}))
	t.Cleanup(srv.Close)

	client, err := esclient.NewClient(context.Background(), &config.Configuration{
		Servers: []string{srv.URL},
		Version: uint(es.ElasticV7),
	}, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	reader := NewSpanReader(SpanReaderParams{
		Searcher:          esclient.SearchClient{Client: client},
		Logger:            zap.NewNop(),
		Tracer:            noop.NewTracerProvider().Tracer("test"),
		MaxTraceDuration:  time.Hour,
		MaxDocCount:       1000,
		TagDotReplacement: "@",
		SpanRotation:      indices.NewPeriodicRotation(config.SpanIndexName, "2006-01-02", 24*time.Hour),
		ServiceRotation:   indices.NewPeriodicRotation(config.ServiceIndexName, "2006-01-02", 24*time.Hour),
	})
	var p builder.Predicate
	start := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	_, err = reader.FindTraceIDs(context.Background(), *traceQuery(start, start.Add(time.Hour), p.Attr("http.url").Matches("GET")))
	require.ErrorIs(t, err, tracestore.ErrFilterInvalid)
}

func traceQuery(start, end time.Time, filter *expression.Call) *dbmodel.TraceQueryParameters {
	return &dbmodel.TraceQueryParameters{
		StartTimeMin: start,
		StartTimeMax: end,
		SearchDepth:  20,
		Filter:       filter,
	}
}

func requireBoundedRegexps(t *testing.T, q esquery.Query) {
	t.Helper()
	src, err := q.Source()
	require.NoError(t, err)
	clauses := regexpClauses(src)
	require.NotEmpty(t, clauses, "expected a regexp clause, got %#v", src)
	for _, clause := range clauses {
		raw, ok := clause["max_determinized_states"]
		require.Truef(t, ok, "regexp clause missing max_determinized_states: %#v", clause)
		n, ok := asInt(raw)
		require.Truef(t, ok, "max_determinized_states has type %T", raw)
		require.Greater(t, n, 0)
		require.LessOrEqual(t, n, maxDeterminizedStates)
		flags, ok := clause["flags"]
		require.Truef(t, ok, "regexp clause missing flags: %#v", clause)
		require.Equal(t, "NONE", flags)
	}
}

func regexpClauses(v any) []map[string]any {
	var out []map[string]any
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			if re, ok := n["regexp"].(map[string]any); ok {
				for _, field := range re {
					if clause, ok := field.(map[string]any); ok {
						out = append(out, clause)
					}
				}
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(v)
	return out
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}
