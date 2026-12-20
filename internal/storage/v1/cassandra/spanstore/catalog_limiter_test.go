// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
)

func newTestCatalogLimiter(ttl time.Duration) (*catalogLimiter, *time.Time) {
	now := time.Unix(1_000_000, 0)
	l := newCatalogLimiter(ttl)
	l.timeNow = func() time.Time { return now }
	return l, &now
}

func op(service, name string) dbmodel.Operation {
	return dbmodel.Operation{ServiceName: service, SpanKind: "server", OperationName: name}
}

func TestCatalogLimiterRejectsLongNames(t *testing.T) {
	l, _ := newTestCatalogLimiter(time.Hour)
	long := strings.Repeat("x", maximumCatalogNameSize)
	short := strings.Repeat("x", maximumCatalogNameSize-1)

	require.ErrorIs(t, l.admit(op(long, "op")), errServiceNameTooLong)
	require.ErrorIs(t, l.admit(op("svc", long)), errOperationNameTooLong)
	require.NoError(t, l.admit(op(short, short)))
	assert.Len(t, l.services, 1)
	assert.Len(t, l.operations, 1)
}

func TestCatalogLimiterCapsServices(t *testing.T) {
	l, _ := newTestCatalogLimiter(time.Hour)
	for i := 0; i < maxServiceNames; i++ {
		require.NoError(t, l.admit(op(fmt.Sprintf("svc-%d", i), "op")))
	}
	require.ErrorIs(t, l.admit(op("svc-new", "op")), errTooManyServices)
	require.NoError(t, l.admit(op("svc-0", "op")), "known service and operation stay admitted")
	require.NoError(t, l.admit(op("svc-0", "op-2")), "known service may add operations")
	assert.Len(t, l.services, maxServiceNames)
}

func TestCatalogLimiterCapsOperationsPerService(t *testing.T) {
	l, _ := newTestCatalogLimiter(time.Hour)
	for i := 0; i < maxOperationsPerService; i++ {
		require.NoError(t, l.admit(op("svc", fmt.Sprintf("op-%d", i))))
	}
	require.ErrorIs(t, l.admit(op("svc", "op-new")), errTooManyOperations)
	require.ErrorIs(t, l.admit(dbmodel.Operation{ServiceName: "svc", SpanKind: "client", OperationName: "op-0"}),
		errTooManyOperations, "span kind is part of the operation identity")
	require.NoError(t, l.admit(op("svc", "op-0")))
	require.NoError(t, l.admit(op("other", "op-new")))
}

func TestCatalogLimiterCapsOperationsAcrossServices(t *testing.T) {
	l, _ := newTestCatalogLimiter(time.Hour)
	services := maxOperationNames / maxOperationsPerService
	for s := 0; s < services; s++ {
		for i := 0; i < maxOperationsPerService; i++ {
			require.NoError(t, l.admit(op(fmt.Sprintf("svc-%d", s), fmt.Sprintf("op-%d", i))))
		}
	}
	err := l.admit(op("svc-new", "op"))
	require.ErrorIs(t, err, errTooManyOperations)
	assert.Contains(t, err.Error(), "across all services")
	assert.Len(t, l.operations, maxOperationNames)
}

func TestCatalogLimiterExpiresUnusedNames(t *testing.T) {
	l, now := newTestCatalogLimiter(time.Hour)
	for i := 0; i < maxServiceNames; i++ {
		require.NoError(t, l.admit(op(fmt.Sprintf("svc-%d", i), "op")))
	}
	*now = now.Add(30 * time.Minute)
	require.NoError(t, l.admit(op("svc-0", "op")), "refreshes svc-0")
	require.ErrorIs(t, l.admit(op("svc-new", "op")), errTooManyServices)

	*now = now.Add(31 * time.Minute)
	require.NoError(t, l.admit(op("svc-new", "op")))
	assert.Len(t, l.services, 2, "only svc-0 and svc-new were seen within the ttl")
	assert.Len(t, l.operations, 2)
	assert.Len(t, l.opsPerService, 2)
	assert.Equal(t, now.Add(-31*time.Minute).Add(time.Hour), l.nextPurge)
}

func TestCatalogLimiterSkipsPurgeBeforeAnyNameCanExpire(t *testing.T) {
	l, now := newTestCatalogLimiter(time.Hour)
	for i := 0; i < maxServiceNames; i++ {
		require.NoError(t, l.admit(op(fmt.Sprintf("svc-%d", i), "op")))
	}
	*now = now.Add(2 * time.Hour)
	l.nextPurge = now.Add(time.Minute)
	require.ErrorIs(t, l.admit(op("svc-new", "op")), errTooManyServices)
	assert.Len(t, l.services, maxServiceNames)
}

func TestCatalogLimiterWithoutTTLNeverExpires(t *testing.T) {
	l, now := newTestCatalogLimiter(0)
	for i := 0; i < maxServiceNames; i++ {
		require.NoError(t, l.admit(op(fmt.Sprintf("svc-%d", i), "op")))
	}
	*now = now.Add(1000 * time.Hour)
	require.ErrorIs(t, l.admit(op("svc-new", "op")), errTooManyServices)
}

func TestSpanWriterRefusesSpanBeforeAnyInsert(t *testing.T) {
	withSpanWriter(t, 0, func(w *spanWriterTest) {
		span := &dbmodel.Span{
			TraceID:       traceId,
			ServiceName:   strings.Repeat("s", maximumCatalogNameSize),
			OperationName: "operation-a",
			Process:       dbmodel.Process{ServiceName: strings.Repeat("s", maximumCatalogNameSize)},
		}
		err := w.writer.WriteSpan(span)
		require.ErrorIs(t, err, errServiceNameTooLong)
		w.session.AssertNotCalled(t, "Query", insertSpan, mock.Anything)
		w.session.AssertNotCalled(t, "Query", serviceNameIndex)
	})
}

func TestCatalogQueriesAreLimited(t *testing.T) {
	assert.True(t, strings.HasSuffix(queryServiceNames, fmt.Sprintf(" LIMIT %d", maxServiceNames)))
	for _, version := range []schemaVersion{previousVersion, latestVersion} {
		table := schemas[version]
		table.materialize()
		for _, stmt := range []string{table.queryStmt, table.queryByKindStmt} {
			assert.True(t, strings.HasSuffix(stmt, fmt.Sprintf(" LIMIT %d", maxOperationsPerService)), stmt)
			assert.Contains(t, stmt, " FROM "+table.tableName+" ")
		}
	}
}
