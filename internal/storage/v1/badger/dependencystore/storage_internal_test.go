// Copyright (c) 2019 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jaegertracing/jaeger-idl/model/v1"
)

func TestIndexSpans(t *testing.T) {
	assert.Nil(t, indexSpans(&model.Trace{})[model.SpanID(1)])

	first := &model.Span{SpanID: model.SpanID(1)}
	second := &model.Span{SpanID: model.SpanID(1)}
	spanByID := indexSpans(&model.Trace{Spans: []*model.Span{first, second}})
	assert.Len(t, spanByID, 1)
	assert.Same(t, first, spanByID[model.SpanID(1)])
}
