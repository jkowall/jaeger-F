// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type operationNameStorageTest struct {
	session        *mocks.Session
	writeCacheTTL  time.Duration
	metricsFactory *metricstest.Factory
	logger         *zap.Logger
	logBuffer      *testutils.Buffer
	storage        *OperationNamesStorage
}

func withOperationNamesStorage(t *testing.T,
	writeCacheTTL time.Duration,
	schemaVersion schemaVersion,
	fn func(s *operationNameStorageTest),
) {
	session := &mocks.Session{}
	logger, logBuffer := testutils.NewLogger()
	metricsFactory := metricstest.NewFactory(0)
	latestTableCheckquery := &mocks.Query{}
	session.On("Query",
		fmt.Sprintf(tableCheckStmt, schemas[latestVersion].tableName), mock.Anything).Return(latestTableCheckquery)
	if schemaVersion == latestVersion {
		latestTableCheckquery.On("Exec").Return(nil)
	} else {
		previousTableCheckquery := &mocks.Query{}
		session.On("Query",
			fmt.Sprintf(tableCheckStmt, schemas[previousVersion].tableName), mock.Anything).Return(previousTableCheckquery)
		latestTableCheckquery.On("Exec").Return(errors.New("table not found"))
		previousTableCheckquery.On("Exec").Return(nil)
	}

	storage, err := NewOperationNamesStorage(session, writeCacheTTL, metricsFactory, logger)
	require.NoError(t, err)

	s := &operationNameStorageTest{
		session:        session,
		writeCacheTTL:  writeCacheTTL,
		metricsFactory: metricsFactory,
		logger:         logger,
		logBuffer:      logBuffer,
		storage:        storage,
	}
	fn(s)
}

// rowsIter returns an iterator that yields n rows.
func rowsIter(n int, closeErr error) *mocks.Iterator {
	iter := &mocks.Iterator{}
	if n > 0 {
		iter.On("Scan", mock.Anything).Return(true).Times(n)
	}
	iter.On("Scan", mock.Anything).Return(false)
	iter.On("Close").Return(closeErr)
	return iter
}

// mockCatalogReads makes the catalog row lookup of any operation return
// lookupRows rows and the count of any service return countRows rows. It must
// be called before a catch-all Query expectation is registered.
func (s *operationNameStorageTest) mockCatalogReads(lookupRows, countRows int) (lookupQuery, countQuery *mocks.Query) {
	lookupQuery = &mocks.Query{}
	lookupQuery.On("Bind", mock.Anything).Return(lookupQuery)
	lookupQuery.On("Iter").Return(func() cassandra.Iterator { return rowsIter(lookupRows, nil) })
	s.session.On("Query", s.storage.table.lookupStmt, mock.Anything).Return(lookupQuery)

	countQuery = &mocks.Query{}
	countQuery.On("Iter").Return(func() cassandra.Iterator { return rowsIter(countRows, nil) })
	s.session.On("Query", s.storage.table.countStmt, mock.Anything).Return(countQuery)
	return lookupQuery, countQuery
}

func TestNewOperationNamesStorage(t *testing.T) {
	t.Run("test operation names storage creation with old schema", func(t *testing.T) {
		withOperationNamesStorage(t, 0, previousVersion, func(s *operationNameStorageTest) {
			assert.NotNil(t, s.storage)
		})
	})

	t.Run("test operation names storage creation with new schema", func(t *testing.T) {
		withOperationNamesStorage(t, 0, latestVersion, func(s *operationNameStorageTest) {
			assert.NotNil(t, s.storage)
		})
	})

	t.Run("test operation names storage creation error", func(t *testing.T) {
		session := &mocks.Session{}
		logger, _ := testutils.NewLogger()
		metricsFactory := metricstest.NewFactory(0)
		query := &mocks.Query{}
		session.On("Query",
			fmt.Sprintf(tableCheckStmt, schemas[latestVersion].tableName),
			mock.Anything).Return(query)
		session.On("Query",
			fmt.Sprintf(tableCheckStmt, schemas[previousVersion].tableName),
			mock.Anything).Return(query)
		query.On("Exec").Return(errors.New("table does not exist"))

		_, err := NewOperationNamesStorage(session, 0, metricsFactory, logger)

		require.EqualError(t, err, "neither table operation_names_v2 nor operation_names exist")
	})
}

func TestOperationNamesStorageWrite(t *testing.T) {
	for _, test := range []struct {
		name          string
		ttl           time.Duration
		schemaVersion schemaVersion
	}{
		{name: "test old schema with 0 ttl", ttl: 0, schemaVersion: previousVersion},
		{name: "test old schema with 1min ttl", ttl: time.Minute, schemaVersion: previousVersion},
		{name: "test new schema with 0 ttl", ttl: 0, schemaVersion: latestVersion},
		{name: "test new schema with 1min ttl", ttl: time.Minute, schemaVersion: latestVersion},
	} {
		t.Run(test.name, func(t *testing.T) {
			withOperationNamesStorage(t, test.ttl, test.schemaVersion, func(s *operationNameStorageTest) {
				execError := errors.New("exec error")
				query := &mocks.Query{}
				query1 := &mocks.Query{}
				query2 := &mocks.Query{}

				if test.schemaVersion == previousVersion {
					query.On("Bind", []any{"service-a", "Operation-b"}).Return(query1)
					query.On("Bind", []any{"service-c", "operation-d"}).Return(query2)
				} else {
					query.On("Bind", []any{"service-a", "", "Operation-b"}).Return(query1)
					query.On("Bind", []any{"service-c", "", "operation-d"}).Return(query2)
				}

				query1.On("Exec").Return(nil)
				query2.On("Exec").Return(execError)
				query2.On("String").Return("select from " + schemas[test.schemaVersion].tableName)

				s.mockCatalogReads(0, 0)
				s.session.On("Query", mock.AnythingOfType("string"), mock.Anything).Return(query)

				err := s.storage.Write(dbmodel.Operation{
					ServiceName:   "service-a",
					OperationName: "Operation-b",
				})
				require.NoError(t, err)

				err = s.storage.Write(dbmodel.Operation{
					ServiceName:   "service-c",
					OperationName: "operation-d",
				})
				require.EqualError(t, err,
					"failed to Exec query 'select from "+
						schemas[test.schemaVersion].tableName+
						"': exec error")
				assert.Equal(t, map[string]string{
					"level": "error",
					"msg":   "Failed to exec query",
					"query": "select from " + schemas[test.schemaVersion].tableName,
					"error": "exec error",
				}, s.logBuffer.JSONLine(0))

				counts, _ := s.metricsFactory.Snapshot()
				assert.Equal(t, map[string]int64{
					"attempts|table=" + schemas[test.schemaVersion].tableName: 2,
					"inserts|table=" + schemas[test.schemaVersion].tableName:  1,
					"errors|table=" + schemas[test.schemaVersion].tableName:   1,
				}, counts, "after first two writes")

				// write again
				err = s.storage.Write(dbmodel.Operation{
					ServiceName:   "service-a",
					OperationName: "Operation-b",
				})
				require.NoError(t, err)

				counts2, _ := s.metricsFactory.Snapshot()
				expCounts := counts
				if test.ttl == 0 {
					// without write cache, the second write must succeed
					expCounts["attempts|table="+schemas[test.schemaVersion].tableName]++
					expCounts["inserts|table="+schemas[test.schemaVersion].tableName]++
				}
				assert.Equal(t, expCounts, counts2)
			})
		})
	}
}

func TestOperationNamesStorageWriteRetriesAfterError(t *testing.T) {
	withOperationNamesStorage(t, time.Minute, latestVersion, func(s *operationNameStorageTest) {
		tableName := schemas[latestVersion].tableName
		query := &mocks.Query{}
		query1 := &mocks.Query{}
		query.On("Bind", []any{"service-a", "", "Operation-b"}).Return(query1)
		query1.On("Exec").Return(errors.New("exec error")).Once()
		query1.On("Exec").Return(nil)
		query1.On("String").Return("select from " + tableName)

		s.mockCatalogReads(0, 0)
		s.session.On("Query", mock.AnythingOfType("string"), mock.Anything).Return(query)

		operation := dbmodel.Operation{
			ServiceName:   "service-a",
			OperationName: "Operation-b",
		}
		err := s.storage.Write(operation)
		require.EqualError(t, err, "failed to Exec query 'select from "+tableName+"': exec error")

		// the failed insert must not stay in the write cache
		err = s.storage.Write(operation)
		require.NoError(t, err)

		// cached after the successful retry
		err = s.storage.Write(operation)
		require.NoError(t, err)

		counts, _ := s.metricsFactory.Snapshot()
		assert.Equal(t, map[string]int64{
			"attempts|table=" + tableName: 2,
			"inserts|table=" + tableName:  1,
			"errors|table=" + tableName:   1,
		}, counts)
	})
}

func TestOperationNamesStorageWriteRejectsLongName(t *testing.T) {
	for _, version := range []schemaVersion{previousVersion, latestVersion} {
		t.Run(string(version), func(t *testing.T) {
			withOperationNamesStorage(t, time.Minute, version, func(s *operationNameStorageTest) {
				// No catalog query is mocked: the name must be refused before any of them.
				err := s.storage.Write(dbmodel.Operation{
					ServiceName:   "service-a",
					OperationName: strings.Repeat("x", maxOperationNameLength+1),
				})
				require.ErrorIs(t, err, ErrOperationNotCataloged)

				counts, _ := s.metricsFactory.Snapshot()
				assert.Equal(t, map[string]int64{"operation_names_rejected": 1}, counts)
			})
		})
	}
}

func TestOperationNamesStorageWriteCapsOperationsPerService(t *testing.T) {
	for _, version := range []schemaVersion{previousVersion, latestVersion} {
		t.Run(string(version), func(t *testing.T) {
			withOperationNamesStorage(t, time.Minute, version, func(s *operationNameStorageTest) {
				tableName := schemas[version].tableName
				s.mockCatalogReads(0, maxOperationsPerService)
				insertQuery := &mocks.Query{}
				insertQuery.On("Bind", mock.Anything).Return(insertQuery)
				insertQuery.On("Exec").Return(nil)
				s.session.On("Query", s.storage.table.insertStmt, mock.Anything).Return(insertQuery)

				operation := dbmodel.Operation{
					ServiceName:   "service-a",
					OperationName: strings.Repeat("x", maxOperationNameLength),
				}
				err := s.storage.Write(operation)
				require.ErrorIs(t, err, ErrOperationNotCataloged)

				// The refusal is not cached, so the next write checks again.
				err = s.storage.Write(operation)
				require.ErrorIs(t, err, ErrOperationNotCataloged)

				insertQuery.AssertNotCalled(t, "Exec")
				counts, _ := s.metricsFactory.Snapshot()
				assert.Equal(t, map[string]int64{"operation_names_rejected": 2}, counts)
				assert.NotContains(t, counts, "inserts|table="+tableName)
			})
		})
	}
}

func TestOperationNamesStorageWriteStoredOperationAtCap(t *testing.T) {
	withOperationNamesStorage(t, 0, latestVersion, func(s *operationNameStorageTest) {
		_, countQuery := s.mockCatalogReads(1, maxOperationsPerService)
		insertQuery := &mocks.Query{}
		insertQuery.On("Bind", []any{"service-a", "server", "operation-b"}).Return(insertQuery)
		insertQuery.On("Exec").Return(nil)
		s.session.On("Query", s.storage.table.insertStmt, mock.Anything).Return(insertQuery)

		err := s.storage.Write(dbmodel.Operation{
			ServiceName:   "service-a",
			SpanKind:      "server",
			OperationName: "operation-b",
		})
		require.NoError(t, err)
		insertQuery.AssertNumberOfCalls(t, "Exec", 1)
		countQuery.AssertNotCalled(t, "Iter")
	})
}

func TestOperationNamesStorageWriteReadErrors(t *testing.T) {
	readErr := errors.New("read error")
	for _, test := range []struct {
		name      string
		lookupErr error
		countErr  error
	}{
		{name: "lookup error", lookupErr: readErr},
		{name: "count error", countErr: readErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			withOperationNamesStorage(t, time.Minute, latestVersion, func(s *operationNameStorageTest) {
				lookupQuery := &mocks.Query{}
				lookupQuery.On("Bind", mock.Anything).Return(lookupQuery)
				lookupQuery.On("Iter").Return(rowsIter(0, test.lookupErr))
				s.session.On("Query", s.storage.table.lookupStmt, mock.Anything).Return(lookupQuery)
				countQuery := &mocks.Query{}
				countQuery.On("Iter").Return(rowsIter(0, test.countErr))
				s.session.On("Query", s.storage.table.countStmt, mock.Anything).Return(countQuery)

				operation := dbmodel.Operation{ServiceName: "service-a", OperationName: "operation-b"}
				err := s.storage.Write(operation)
				require.EqualError(t, err, "error reading operation_names_v2 from storage: read error")
				require.NotErrorIs(t, err, ErrOperationNotCataloged)
				assert.Nil(t, s.storage.operationNames.Get("service-a||operation-b"))
			})
		})
	}
}

func TestOperationNamesStorageGetOperationsIsBounded(t *testing.T) {
	for _, test := range []struct {
		schemaVersion schemaVersion
		spanKind      string
		expStmt       string
	}{
		{
			schemaVersion: previousVersion,
			expStmt:       "SELECT operation_name FROM operation_names WHERE service_name = ? LIMIT 128",
		},
		{
			schemaVersion: latestVersion,
			expStmt:       "SELECT span_kind, operation_name FROM operation_names_v2 WHERE service_name = ? LIMIT 128",
		},
		{
			schemaVersion: latestVersion,
			spanKind:      "server",
			expStmt: "SELECT span_kind, operation_name FROM operation_names_v2 " +
				"WHERE service_name = ? AND span_kind = ? LIMIT 128",
		},
	} {
		t.Run(test.expStmt, func(t *testing.T) {
			withOperationNamesStorage(t, 0, test.schemaVersion, func(s *operationNameStorageTest) {
				// The iterator yields more rows than the limit; the reader must stop at it.
				query := &mocks.Query{}
				query.On("Iter").Return(rowsIter(maxOperationsPerService+10, nil))
				s.session.On("Query", test.expStmt, mock.Anything).Return(query)

				ops, err := s.storage.GetOperations(tracestore.OperationQueryParams{
					ServiceName: "service-a",
					SpanKind:    test.spanKind,
				})
				require.NoError(t, err)
				assert.Len(t, ops, maxOperationsPerService)
			})
		})
	}
}

func TestOperationNamesStorageGetServices(t *testing.T) {
	scanError := errors.New("scan error")
	for _, test := range []struct {
		name          string
		schemaVersion schemaVersion
		expErr        error
		expRes        []tracestore.Operation
	}{
		{
			name:          "test old schema without error",
			schemaVersion: previousVersion,
			expRes:        []tracestore.Operation{{Name: "foo"}},
		},
		{
			name:          "test new schema without error",
			schemaVersion: latestVersion,
			expRes:        []tracestore.Operation{{SpanKind: "foo", Name: "bar"}},
		},
		{name: "test old schema with scan error", schemaVersion: previousVersion, expErr: scanError},
		{name: "test new schema with scan error", schemaVersion: latestVersion, expErr: scanError},
	} {
		t.Run(test.name, func(t *testing.T) {
			withOperationNamesStorage(t, 0, test.schemaVersion, func(s *operationNameStorageTest) {
				assignPtr := func(vals ...string) any {
					return mock.MatchedBy(func(args []any) bool {
						if len(args) != len(vals) {
							return false
						}
						for i, arg := range args {
							ptr, ok := arg.(*string)
							if !ok {
								return false
							}
							*ptr = vals[i]
						}
						return true
					})
				}

				iter := &mocks.Iterator{}
				if test.schemaVersion == previousVersion {
					iter.On("Scan", assignPtr("foo")).Return(true).Once()
				} else {
					iter.On("Scan", assignPtr("foo", "bar")).Return(true).Once()
				}
				iter.On("Scan", mock.Anything).Return(false) // false to stop the loop
				iter.On("Close").Return(test.expErr)

				query := &mocks.Query{}
				query.On("Iter").Return(iter)

				s.session.On("Query", mock.AnythingOfType("string"), mock.Anything).Return(query)
				services, err := s.storage.GetOperations(tracestore.OperationQueryParams{
					ServiceName: "service-a",
				})
				if test.expErr == nil {
					require.NoError(t, err)
					assert.Equal(t, test.expRes, services)
				} else {
					require.EqualError(
						t,
						err,
						fmt.Sprintf("error reading %s from storage: %s",
							schemas[test.schemaVersion].tableName,
							test.expErr.Error()),
					)
				}
			})
		})
	}
}
