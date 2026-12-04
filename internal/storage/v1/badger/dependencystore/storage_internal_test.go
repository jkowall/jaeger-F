// Copyright (c) 2019 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

func TestSpansByID(t *testing.T) {
	assert.Empty(t, spansByID(&model.Trace{}))

	first := &model.Span{SpanID: model.SpanID(1), OperationName: "first"}
	duplicate := &model.Span{SpanID: model.SpanID(1), OperationName: "duplicate"}
	other := &model.Span{SpanID: model.SpanID(2)}
	spanByID := spansByID(&model.Trace{Spans: []*model.Span{first, duplicate, other}})
	assert.Len(t, spanByID, 2)
	assert.Same(t, first, spanByID[model.SpanID(1)])
	assert.Same(t, other, spanByID[model.SpanID(2)])
	assert.Nil(t, spanByID[model.SpanID(3)])
}
