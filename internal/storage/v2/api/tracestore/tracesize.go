// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import "context"

type maxTraceSizeKey struct{}

// WithMaxTraceSize returns a context that tells a Reader the most spans per trace the
// caller will use. The query service sets it from its max_trace_size, so a Reader that
// would otherwise load every span of a trace before yielding it can stop at the cap
// instead of allocating the whole trace. A value <= 0 means no cap.
func WithMaxTraceSize(ctx context.Context, maxSpans int) context.Context {
	if maxSpans <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxTraceSizeKey{}, maxSpans)
}

// MaxTraceSize returns the per-trace span cap set by WithMaxTraceSize, or 0 when there is none.
//
// A Reader that honors it yields at most that many spans for any one trace and marks a
// trace it cut short the same way the query service marks one it truncates
// (jptrace.MarkTraceTruncated). A Reader that does not honor it is still correct: the query
// service truncates aggregated traces itself, but only after the Reader has loaded them.
func MaxTraceSize(ctx context.Context) int {
	n, _ := ctx.Value(maxTraceSizeKey{}).(int)
	return n
}
