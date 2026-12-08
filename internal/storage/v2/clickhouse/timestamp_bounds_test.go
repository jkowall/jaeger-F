// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configoptional"
)

func TestDefaultConfiguration_TTLDeletesPartitions(t *testing.T) {
	cfg := DefaultConfiguration()
	require.GreaterOrEqual(t, cfg.TTL, 24*time.Hour)
	require.Zero(t, cfg.TTL%time.Second)

	cfg.Addresses = []string{"localhost:9000"}
	cfg.CreateSchema = true
	cfg.TableEngine.MergeTree = configoptional.Some(MergeTreeEngine{})
	builder, err := buildSchema(cfg)
	require.NoError(t, err)

	var spans string
	for _, stmt := range builder.statements {
		if stmt.name == "spans table" {
			spans = stmt.query
		}
	}
	require.NotEmpty(t, spans)
	require.Regexp(t, regexp.MustCompile(`TTL start_time \+ INTERVAL [1-9][0-9]* SECOND DELETE`), spans)
}
