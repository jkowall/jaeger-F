// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"strconv"

	"google.golang.org/grpc/metadata"

	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// maxTraceSizeHeader carries tracestore.MaxTraceSize from the storage client to the storage
// server, so a remote backend stops loading a trace at the cap the query service set.
const maxTraceSizeHeader = "jaeger-max-trace-size"

func withOutgoingMaxTraceSize(ctx context.Context) context.Context {
	if n := tracestore.MaxTraceSize(ctx); n > 0 {
		return metadata.AppendToOutgoingContext(ctx, maxTraceSizeHeader, strconv.Itoa(n))
	}
	return ctx
}

// withIncomingMaxTraceSize applies the smallest valid cap the client sent; a cap only lowers
// what the server loads, so honoring it needs no trust in the client.
func withIncomingMaxTraceSize(ctx context.Context) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	maxSpans := 0
	for _, v := range md.Get(maxTraceSizeHeader) {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			continue
		}
		if maxSpans == 0 || n < maxSpans {
			maxSpans = n
		}
	}
	return tracestore.WithMaxTraceSize(ctx, maxSpans)
}
