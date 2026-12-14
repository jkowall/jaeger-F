// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"fmt"
	"time"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
)

const (
	// DefaultMaxSearchWindow is the longest start-time window a search may cover when no other
	// limit is configured. A search reads the spans in its window to find its matches, so an
	// unbounded window lets one request scan the whole store.
	DefaultMaxSearchWindow = 24 * time.Hour
	// DefaultMaxDurationSortWindow is the longest start-time window a span search may cover when
	// its first sort term is the span duration and no other limit is configured. No backend keeps
	// spans ordered by duration, so such a search sorts every span in the window before it keeps
	// one page.
	DefaultMaxDurationSortWindow = time.Hour
)

// SearchWindowLimits bounds the start-time window of a search. A zero field takes its default.
type SearchWindowLimits struct {
	MaxSearchWindow       time.Duration
	MaxDurationSortWindow time.Duration
}

func (l SearchWindowLimits) maxSearchWindow() time.Duration {
	if l.MaxSearchWindow <= 0 {
		return DefaultMaxSearchWindow
	}
	return l.MaxSearchWindow
}

func (l SearchWindowLimits) maxDurationSortWindow() time.Duration {
	limit := l.MaxDurationSortWindow
	if limit <= 0 {
		limit = DefaultMaxDurationSortWindow
	}
	return min(limit, l.maxSearchWindow())
}

// CheckTraceSearch refuses a trace search whose start-time window is missing a bound or is
// longer than the limit.
func (l SearchWindowLimits) CheckTraceSearch(query TraceQueryParams) error {
	return checkSearchWindow(query.StartTimeMin, query.StartTimeMax, l.maxSearchWindow(), "")
}

// CheckSpanSearch refuses a span search whose start-time window is missing a bound or is longer
// than the limit, which is shorter when the first sort term is the span duration.
func (l SearchWindowLimits) CheckSpanSearch(query SpanQueryParams) error {
	if sortsByDurationFirst(query.OrderBy) {
		return checkSearchWindow(query.StartTimeMin, query.StartTimeMax, l.maxDurationSortWindow(), " when sorting by duration")
	}
	return checkSearchWindow(query.StartTimeMin, query.StartTimeMax, l.maxSearchWindow(), "")
}

func checkSearchWindow(from, to time.Time, limit time.Duration, context string) error {
	if from.IsZero() || to.IsZero() {
		return fmt.Errorf("%w: the search time window needs both a min and a max start time", ErrInvalidQuery)
	}
	if !from.Before(to) {
		return fmt.Errorf("%w: min start time must be before max start time", ErrInvalidQuery)
	}
	if to.After(from.Add(limit)) {
		return fmt.Errorf("%w: the search time window cannot be longer than %s%s", ErrInvalidQuery, limit, context)
	}
	return nil
}

func sortsByDurationFirst(order []SpanSortOrder) bool {
	if len(order) == 0 {
		return false
	}
	ref, ok := order[0].Expression.(*expression.FieldRef)
	return ok && ref.Name == expression.SpanFieldDuration
}
