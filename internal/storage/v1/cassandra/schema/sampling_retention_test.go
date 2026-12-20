// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/config"
)

// TestSamplingTablesExpireWithinTraceRetention renders every schema the
// product still ships and requires operation_throughput and
// sampling_probabilities to expire on their own, no later than the trace
// table in the same schema. Existing clusters are created with these
// templates, and CreateSchemaIfNotPresent only runs CREATE TABLE IF NOT
// EXISTS, so a table created without a default time-to-live keeps that
// forever.
func TestSamplingTablesExpireWithinTraceRetention(t *testing.T) {
	t.Run("creator", func(t *testing.T) {
		session := &recordingSession{}
		cfg := config.DefaultConfiguration().Schema
		cfg.Keyspace = "jaeger_v1_dc1"
		cfg.ReplicationFactor = 1
		require.NoError(t, NewSchemaCreator(session, cfg).CreateSchemaIfNotPresent())
		assertSamplingTablesExpire(t, strings.Join(session.statements, "\n"))
	})

	for _, version := range []string{"3", "4"} {
		t.Run("create.sh v"+version, func(t *testing.T) {
			cmd := exec.Command("bash", "create.sh")
			cmd.Env = append(os.Environ(), "MODE=test", "VERSION="+version)
			out, err := cmd.Output()
			require.NoError(t, err)
			assertSamplingTablesExpire(t, string(out))
		})
	}
}

func assertSamplingTablesExpire(t *testing.T, cql string) {
	t.Helper()
	stmts := createTableStatements(cql)
	traceTTL, ok := defaultTTL(tableStatement(stmts, ".traces"))
	require.True(t, ok, "trace table has no default time-to-live to compare against")
	require.Positive(t, traceTTL)

	for _, table := range []string{".operation_throughput", ".sampling_probabilities"} {
		stmt := tableStatement(stmts, table)
		require.NotEmpty(t, stmt, "schema does not create %s", table)
		ttl, hasTTL := defaultTTL(stmt)
		require.Truef(t, hasTTL, "%s is created without default_time_to_live", table)
		require.Positivef(t, ttl, "%s default time-to-live is not positive", table)
		require.LessOrEqualf(t, ttl, traceTTL, "%s outlives the trace table", table)
	}
}

func createTableStatements(cql string) []string {
	var stmts []string
	for _, part := range strings.Split(cql, ";") {
		if strings.Contains(strings.ToUpper(part), "CREATE TABLE") {
			stmts = append(stmts, part)
		}
	}
	return stmts
}

func tableStatement(stmts []string, suffix string) string {
	for _, stmt := range stmts {
		if strings.Contains(stmt, suffix) {
			return stmt
		}
	}
	return ""
}

var defaultTTLPattern = regexp.MustCompile(`(?i)default_time_to_live\s*=\s*(\d+)`)

func defaultTTL(stmt string) (int, bool) {
	match := defaultTTLPattern.FindStringSubmatch(stmt)
	if match == nil {
		return 0, false
	}
	ttl, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false
	}
	return ttl, true
}

// recordingSession stores the CQL executed by Creator. It does not interpret
// Cassandra; the assertions read the statements the product actually sends.
type recordingSession struct {
	statements []string
}

func (s *recordingSession) Query(stmt string, _ ...any) cassandra.Query {
	return &recordingQuery{session: s, stmt: stmt}
}

func (*recordingSession) Close() {}

type recordingQuery struct {
	session *recordingSession
	stmt    string
}

func (q *recordingQuery) Exec() error {
	q.session.statements = append(q.session.statements, q.stmt)
	return nil
}

func (q *recordingQuery) String() string { return q.stmt }

func (*recordingQuery) ScanCAS(_ ...any) (bool, error) { return true, nil }

func (q *recordingQuery) Iter() cassandra.Iterator { return &recordingIter{} }

func (q *recordingQuery) Bind(v ...any) cassandra.Query { return q }

func (q *recordingQuery) Consistency(cassandra.Consistency) cassandra.Query { return q }

func (q *recordingQuery) PageSize(int) cassandra.Query { return q }

type recordingIter struct{}

func (*recordingIter) Scan(_ ...any) bool { return false }

func (*recordingIter) Close() error { return nil }
