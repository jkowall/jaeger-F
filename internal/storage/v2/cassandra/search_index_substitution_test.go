// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package cassandra

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.uber.org/zap/zaptest"

	casconfig "github.com/jaegertracing/jaeger/internal/storage/cassandra/config"
	cassandrav1 "github.com/jaegertracing/jaeger/internal/storage/v1/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	ctracestore "github.com/jaegertracing/jaeger/internal/storage/v2/cassandra/tracestore"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

// serviceNameBuckets is the modulus indexByService uses when it chooses the
// service_name_index partition. The test uses it only to build two spans that
// land on the same partition; the assertion is on search results.
const serviceNameBuckets = 10

// TestSameTimestampSpanDoesNotDropEarlierTraceFromSearch writes two spans that
// share a service name, an operation name, and a start timestamp, then searches
// the way a query for that service does. The earlier trace must stay listed.
// A later span from another sender must not take its place in either the
// service index or the service-and-operation index.
//
// The Go schema is what the storage factory installs. The shell template is
// the schema the cassandra-schema image applies. Both are exercised.
func TestSameTimestampSpanDoesNotDropEarlierTraceFromSearch(t *testing.T) {
	t.Run("go schema", func(t *testing.T) {
		keyspace := "jaeger_idx_go"
		cfg := testCassandraConfig(keyspace, true)
		store := openCassandraStore(t, cfg)
		assertEarlierTraceStaysSearchable(t, store.writer, store.reader, keyspace)
	})

	t.Run("shell schema", func(t *testing.T) {
		keyspace := "jaeger_idx_cql"
		applyShellSchema(t, keyspace)
		cfg := testCassandraConfig(keyspace, false)
		store := openCassandraStore(t, cfg)
		assertEarlierTraceStaysSearchable(t, store.writer, store.reader, keyspace)
	})
}

type cassandraStore struct {
	writer tracestore.Writer
	reader tracestore.Reader
}

func testCassandraConfig(keyspace string, createSchema bool) casconfig.Configuration {
	cfg := casconfig.DefaultConfiguration()
	cfg.Schema.Keyspace = keyspace
	cfg.Schema.CreateSchema = createSchema
	// SimpleStrategy does not depend on the node's snitch datacenter name.
	cfg.Schema.Datacenter = ""
	cfg.Connection.Servers = []string{os.Getenv("CASSANDRA_CONTACT_POINTS")}
	if cfg.Connection.Servers[0] == "" {
		cfg.Connection.Servers = []string{"127.0.0.1"}
	}
	cfg.Connection.Timeout = 15 * time.Second
	cfg.Connection.DisableAutoDiscovery = true
	cfg.Query.Timeout = 30 * time.Second
	cfg.Connection.TLS = configtls.ClientConfig{Insecure: true}
	username := os.Getenv("CASSANDRA_USERNAME")
	password := os.Getenv("CASSANDRA_PASSWORD")
	if username != "" && password != "" {
		cfg.Connection.Authenticator.Basic.Username = username
		cfg.Connection.Authenticator.Basic.Password = password
		cfg.Connection.Authenticator.Basic.AllowedAuthenticators = []string{
			"org.apache.cassandra.auth.PasswordAuthenticator",
		}
	}
	return cfg
}

func openCassandraStore(t *testing.T, cfg casconfig.Configuration) cassandraStore {
	t.Helper()
	tel := telemetry.NoopSettings()
	tel.Logger = zaptest.NewLogger(t)
	factory, err := NewFactory(cassandrav1.Options{
		Configuration: cfg,
		Index: cassandrav1.IndexConfig{
			Logs:        true,
			Tags:        true,
			ProcessTags: true,
		},
		SpanStoreWriteCacheTTL: time.Hour,
	}, tel)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, factory.Close())
		dropKeyspace(cfg)
	})

	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	reader, err := factory.CreateTraceReader()
	require.NoError(t, err)
	return cassandraStore{writer: writer, reader: reader}
}

func dropKeyspace(cfg casconfig.Configuration) {
	keyspace := cfg.Schema.Keyspace
	cfg.Schema.Keyspace = ""
	cfg.Schema.CreateSchema = false
	session, err := cassandrav1.NewSession(&cfg)
	if err != nil {
		return
	}
	defer session.Close()
	_ = session.Query(fmt.Sprintf("DROP KEYSPACE IF EXISTS %s", keyspace)).Exec()
}

func applyShellSchema(t *testing.T, keyspace string) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	schemaPath := filepath.Join(filepath.Dir(thisFile), "../../v1/cassandra/schema/v004.cql.tmpl")
	raw, err := os.ReadFile(schemaPath)
	require.NoError(t, err)

	rendered := strings.NewReplacer(
		"${keyspace}", keyspace,
		"${replication}", "{'class': 'SimpleStrategy', 'replication_factor': '1'}",
		"${trace_ttl}", "172800",
		"${dependencies_ttl}", "172800",
		"${compaction_window_size}", "1",
		"${compaction_window_unit}", "HOURS",
	).Replace(string(raw))

	cfg := testCassandraConfig("", false)
	session, err := cassandrav1.NewSession(&cfg)
	require.NoError(t, err)
	defer session.Close()
	for _, stmt := range cqlStatements(rendered) {
		require.NoError(t, session.Query(stmt).Exec(), "schema statement failed:\n%s", stmt)
	}
}

// cqlStatements strips `--` comments and splits on semicolons, matching the
// splitter the Go schema creator uses for its own template.
func cqlStatements(file string) []string {
	var extracted [][]byte
	for _, line := range bytes.Split([]byte(file), []byte("\n")) {
		if comment := bytes.Index(line, []byte("--")); comment != -1 {
			line = line[:comment]
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		extracted = append(extracted, line)
	}
	var query strings.Builder
	var queries []string
	for _, line := range extracted {
		query.Write(line)
		query.WriteByte('\n')
		if bytes.HasSuffix(line, []byte(";")) {
			queries = append(queries, strings.TrimSpace(query.String()))
			query.Reset()
		}
	}
	return queries
}

func assertEarlierTraceStaysSearchable(t *testing.T, writer tracestore.Writer, reader tracestore.Reader, keyspace string) {
	t.Helper()
	ctx := context.Background()
	service := "shared-collector-" + keyspace
	operation := "GET /charges"
	start := time.Now().UTC().Truncate(time.Microsecond)

	victimID := pcommon.TraceID{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	attackerID := pcommon.TraceID{2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}
	victim := traceWithTimestamp(victimID, pcommon.SpanID{1}, service, operation, start, "")
	attacker := traceWithCollidingServiceBucket(t, attackerID, service, operation, start, victim)

	require.NoError(t, writer.WriteTraces(ctx, victim))
	// A later write has to carry a newer Cassandra timestamp than the first,
	// which is what a second sender's insert does.
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, writer.WriteTraces(ctx, attacker))

	require.NotZero(t, storedSpanCount(t, reader, victimID), "victim span row was not stored")
	require.NotZero(t, storedSpanCount(t, reader, attackerID), "later span row was not stored")

	query := tracestore.TraceQueryParams{
		ServiceName:   service,
		OperationName: operation,
		Attributes:    pcommon.NewMap(),
		StartTimeMin:  start.Add(-time.Minute),
		StartTimeMax:  start.Add(time.Minute),
		SearchDepth:   20,
	}
	t.Run("operation search", func(t *testing.T) {
		found := findTraceIDs(t, reader, query)
		require.Containsf(t, found, victimID,
			"operation search dropped the earlier trace after a later span reused its service, operation, and start time; search returned %s",
			formatTraceIDs(found))
	})

	serviceQuery := query
	serviceQuery.OperationName = ""
	t.Run("service search", func(t *testing.T) {
		found := findTraceIDs(t, reader, serviceQuery)
		require.Containsf(t, found, victimID,
			"service search dropped the earlier trace after a later span reused its service and start time in the same hash bucket; search returned %s",
			formatTraceIDs(found))
	})
}

func traceWithTimestamp(traceID pcommon.TraceID, spanID pcommon.SpanID, service, operation string, start time.Time, marker string) ptrace.Traces {
	td := ptrace.NewTraces()
	resource := td.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", service)
	span := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetTraceID(traceID)
	span.SetSpanID(spanID)
	span.SetName(operation)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Millisecond)))
	if marker != "" {
		span.Attributes().PutStr("marker", marker)
	}
	return td
}

// traceWithCollidingServiceBucket varies span content until the service-name
// index bucket matches the victim. That is the same bucket indexByService
// computes from the span hash.
func traceWithCollidingServiceBucket(t *testing.T, traceID pcommon.TraceID, service, operation string, start time.Time, victim ptrace.Traces) ptrace.Traces {
	t.Helper()
	victimSpans := ctracestore.ToDBModel(victim)
	require.NotEmpty(t, victimSpans)
	victimBucket := uint64(victimSpans[0].SpanHash) % serviceNameBuckets

	for i := 0; i < 200; i++ {
		spanID := pcommon.SpanID{}
		spanID[7] = byte(i + 1)
		candidate := traceWithTimestamp(traceID, spanID, service, operation, start, fmt.Sprintf("variant-%d", i))
		spans := ctracestore.ToDBModel(candidate)
		require.NotEmpty(t, spans)
		if uint64(spans[0].SpanHash)%serviceNameBuckets == victimBucket {
			return candidate
		}
	}
	t.Fatalf("could not build a span that shares the service-name index bucket %d", victimBucket)
	return ptrace.Traces{}
}

func findTraceIDs(t *testing.T, reader tracestore.Reader, query tracestore.TraceQueryParams) []pcommon.TraceID {
	t.Helper()
	var ids []pcommon.TraceID
	for page, err := range reader.FindTraceIDs(context.Background(), query) {
		require.NoError(t, err)
		for _, found := range page.Results {
			ids = append(ids, found.TraceID)
		}
	}
	return ids
}

func storedSpanCount(t *testing.T, reader tracestore.Reader, traceID pcommon.TraceID) int {
	t.Helper()
	count := 0
	for batch, err := range reader.GetTraces(context.Background(), tracestore.GetTraceParams{TraceID: traceID}) {
		require.NoError(t, err)
		for _, td := range batch {
			count += td.SpanCount()
		}
	}
	return count
}

func formatTraceIDs(ids []pcommon.TraceID) string {
	if len(ids) == 0 {
		return "none"
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = id.String()
	}
	return strings.Join(parts, ", ")
}
