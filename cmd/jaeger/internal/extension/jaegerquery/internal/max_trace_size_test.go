// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// TestDefaultMaxTraceSizeIsFinite checks the query-service default. Zero means
// keep every span of a trace, so a trace read retains every row the storage
// returned for as long as the request runs.
func TestDefaultMaxTraceSizeIsFinite(t *testing.T) {
	opts := DefaultQueryOptions()
	require.Positive(t, opts.MaxTraceSize)
	require.LessOrEqual(t, opts.MaxTraceSize, int(tracestore.MaxPageSize))
}
