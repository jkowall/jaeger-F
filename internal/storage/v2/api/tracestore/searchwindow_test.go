// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
)

func TestSearchWindowLimits_CheckTraceSearch(t *testing.T) {
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		limits  SearchWindowLimits
		from    time.Time
		to      time.Time
		wantErr string
	}{
		{name: "default limit", from: start, to: start.Add(DefaultMaxSearchWindow)},
		{name: "past default limit", from: start, to: start.Add(DefaultMaxSearchWindow + time.Nanosecond), wantErr: "cannot be longer than 24h0m0s"},
		{name: "configured limit", limits: SearchWindowLimits{MaxSearchWindow: 48 * time.Hour}, from: start, to: start.Add(48 * time.Hour)},
		{name: "past configured limit", limits: SearchWindowLimits{MaxSearchWindow: time.Minute}, from: start, to: start.Add(time.Hour), wantErr: "cannot be longer than 1m0s"},
		{name: "missing min", to: start, wantErr: "needs both"},
		{name: "missing max", from: start, wantErr: "needs both"},
		{name: "reversed", from: start.Add(time.Minute), to: start, wantErr: "must be before"},
		{name: "decades", from: time.Unix(0, 0), to: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), wantErr: "cannot be longer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.limits.CheckTraceSearch(TraceQueryParams{StartTimeMin: tt.from, StartTimeMax: tt.to})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidQuery)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSearchWindowLimits_CheckSpanSearch(t *testing.T) {
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	byDuration := []SpanSortOrder{OrderBySpanField(expression.SpanFieldDuration, SortDescending)}
	byStartTime := []SpanSortOrder{OrderBySpanField(expression.SpanFieldStartTime, SortDescending)}
	query := func(to time.Time, order []SpanSortOrder) SpanQueryParams {
		return SpanQueryParams{StartTimeMin: start, StartTimeMax: to, OrderBy: order}
	}

	var defaults SearchWindowLimits
	require.NoError(t, defaults.CheckSpanSearch(query(start.Add(DefaultMaxSearchWindow), nil)))
	require.NoError(t, defaults.CheckSpanSearch(query(start.Add(DefaultMaxSearchWindow), byStartTime)))
	require.NoError(t, defaults.CheckSpanSearch(query(start.Add(DefaultMaxDurationSortWindow), byDuration)))
	err := defaults.CheckSpanSearch(query(start.Add(DefaultMaxDurationSortWindow+time.Nanosecond), byDuration))
	require.ErrorIs(t, err, ErrInvalidQuery)
	require.ErrorContains(t, err, "when sorting by duration")
	require.ErrorIs(t, defaults.CheckSpanSearch(query(start.Add(DefaultMaxSearchWindow+time.Nanosecond), nil)), ErrInvalidQuery)

	configured := SearchWindowLimits{MaxDurationSortWindow: 2 * time.Hour}
	require.NoError(t, configured.CheckSpanSearch(query(start.Add(2*time.Hour), byDuration)))

	// The duration-sort limit never exceeds the overall limit.
	capped := SearchWindowLimits{MaxSearchWindow: time.Minute, MaxDurationSortWindow: time.Hour}
	require.ErrorIs(t, capped.CheckSpanSearch(query(start.Add(time.Hour), byDuration)), ErrInvalidQuery)
}
