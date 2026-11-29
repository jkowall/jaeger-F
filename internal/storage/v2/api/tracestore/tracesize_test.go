// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMaxTraceSize(t *testing.T) {
	ctx := context.Background()
	assert.Equal(t, 0, MaxTraceSize(ctx))
	assert.Equal(t, 5, MaxTraceSize(WithMaxTraceSize(ctx, 5)))
	assert.Equal(t, 0, MaxTraceSize(WithMaxTraceSize(ctx, 0)))
	assert.Equal(t, 0, MaxTraceSize(WithMaxTraceSize(ctx, -1)))
	assert.Equal(t, 3, MaxTraceSize(WithMaxTraceSize(WithMaxTraceSize(ctx, 5), 3)))
}
