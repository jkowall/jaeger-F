// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/cache"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casmetrics "github.com/jaegertracing/jaeger/internal/storage/cassandra/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/cassandra/spanstore/dbmodel"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

const (
	// latestVersion of operation_names table
	// increase the version if your table schema changes require code change
	latestVersion = schemaVersion("v2")

	// previous version of operation_names table
	// if latest version does not work, will fail back to use previous version
	previousVersion = schemaVersion("v1")

	// tableCheckStmt the query statement used to check if a table exists or not
	tableCheckStmt = "SELECT * from %s limit 1"

	// maxOperationNameLength is the longest operation name, in bytes, that is
	// added to the operation catalog.
	maxOperationNameLength = 256

	// maxOperationsPerService bounds both the catalog rows stored for one service
	// and the rows a single GetOperations call reads, so the catalog of a service
	// cannot grow, or be loaded into memory, without limit.
	maxOperationsPerService = 128

	// operationWriteLockStripes is the number of locks that serialize the
	// count-then-insert of new catalog rows, striped by service name.
	operationWriteLockStripes = 64
)

// ErrOperationNotCataloged is wrapped by the error Write returns when it does
// not add an operation to the catalog because the name is too long or the
// service already has maxOperationsPerService operations. The span itself is
// unaffected and is stored and indexed as usual.
var ErrOperationNotCataloged = errors.New("operation not added to the operation catalog")

type schemaVersion string

type tableMeta struct {
	tableName       string
	insertStmt      string
	queryByKindStmt string
	queryStmt       string
	// lookupStmt reads the catalog row of one operation. It takes the same bind
	// values as insertStmt.
	lookupStmt string
	// countStmt reads at most maxOperationsPerService catalog rows of a service.
	countStmt        string
	createWriteQuery func(query cassandra.Query, service, kind, opName string) cassandra.Query
	getOperations    func(
		s *OperationNamesStorage,
		query tracestore.OperationQueryParams,
	) ([]tracestore.Operation, error)
}

func (t *tableMeta) materialize() {
	t.insertStmt = fmt.Sprintf(t.insertStmt, t.tableName)
	t.queryByKindStmt = fmt.Sprintf(t.queryByKindStmt, t.tableName, maxOperationsPerService)
	t.queryStmt = fmt.Sprintf(t.queryStmt, t.tableName, maxOperationsPerService)
	t.lookupStmt = fmt.Sprintf(t.lookupStmt, t.tableName)
	t.countStmt = fmt.Sprintf(t.countStmt, t.tableName, maxOperationsPerService)
}

var schemas = map[schemaVersion]tableMeta{
	previousVersion: {
		tableName:       "operation_names",
		insertStmt:      "INSERT INTO %s(service_name, operation_name) VALUES (?, ?)",
		queryByKindStmt: "SELECT operation_name FROM %s WHERE service_name = ? LIMIT %d",
		queryStmt:       "SELECT operation_name FROM %s WHERE service_name = ? LIMIT %d",
		lookupStmt:      "SELECT operation_name FROM %s WHERE service_name = ? AND operation_name = ? LIMIT 1",
		countStmt:       "SELECT operation_name FROM %s WHERE service_name = ? LIMIT %d",
		getOperations:   getOperationsV1,
		createWriteQuery: func(query cassandra.Query, service, _ /* kind*/, opName string) cassandra.Query {
			return query.Bind(service, opName)
		},
	},
	latestVersion: {
		tableName:       "operation_names_v2",
		insertStmt:      "INSERT INTO %s(service_name, span_kind, operation_name) VALUES (?, ?, ?)",
		queryByKindStmt: "SELECT span_kind, operation_name FROM %s WHERE service_name = ? AND span_kind = ? LIMIT %d",
		queryStmt:       "SELECT span_kind, operation_name FROM %s WHERE service_name = ? LIMIT %d",
		lookupStmt: "SELECT operation_name FROM %s " +
			"WHERE service_name = ? AND span_kind = ? AND operation_name = ? LIMIT 1",
		countStmt:     "SELECT operation_name FROM %s WHERE service_name = ? LIMIT %d",
		getOperations: getOperationsV2,
		createWriteQuery: func(query cassandra.Query, service, kind, opName string) cassandra.Query {
			return query.Bind(service, kind, opName)
		},
	},
}

// OperationNamesStorage stores known operation names by service.
type OperationNamesStorage struct {
	// CQL statements are public so that Cassandra2 storage can override them
	schemaVersion  schemaVersion
	table          tableMeta
	session        cassandra.Session
	writeCacheTTL  time.Duration
	metrics        *casmetrics.Table
	rejected       metrics.Counter
	operationNames cache.Cache
	logger         *zap.Logger
	writeLocks     [operationWriteLockStripes]sync.Mutex
}

// NewOperationNamesStorage returns a new OperationNamesStorage
func NewOperationNamesStorage(
	session cassandra.Session,
	writeCacheTTL time.Duration,
	metricsFactory metrics.Factory,
	logger *zap.Logger,
) (*OperationNamesStorage, error) {
	schemaVersion := latestVersion
	if !tableExist(session, schemas[schemaVersion].tableName) {
		if !tableExist(session, schemas[previousVersion].tableName) {
			return nil, fmt.Errorf("neither table %s nor %s exist",
				schemas[schemaVersion].tableName, schemas[previousVersion].tableName)
		}
		schemaVersion = previousVersion
	}
	table := schemas[schemaVersion]
	table.materialize()

	return &OperationNamesStorage{
		session:       session,
		schemaVersion: schemaVersion,
		table:         table,
		metrics:       casmetrics.NewTable(metricsFactory, schemas[schemaVersion].tableName),
		rejected:      metricsFactory.Counter(metrics.Options{Name: "operation_names_rejected"}),
		writeCacheTTL: writeCacheTTL,
		logger:        logger,
		operationNames: cache.NewLRUWithOptions(
			100000,
			&cache.Options{
				TTL:             writeCacheTTL,
				InitialCapacity: 10000,
			},
		),
	}, nil
}

// Write saves Operation and Service name tuples. It refuses, with an error
// wrapping ErrOperationNotCataloged, an operation name longer than
// maxOperationNameLength and a new operation of a service that already has
// maxOperationsPerService operations stored.
func (s *OperationNamesStorage) Write(operation dbmodel.Operation) error {
	if n := len(operation.OperationName); n > maxOperationNameLength {
		s.rejected.Inc(1)
		return fmt.Errorf("%w: operation name is %d bytes, the limit is %d",
			ErrOperationNotCataloged, n, maxOperationNameLength)
	}
	key := fmt.Sprintf(
		"%s|%s|%s",
		operation.ServiceName,
		operation.SpanKind,
		operation.OperationName,
	)
	if inCache := checkWriteCache(key, s.operationNames, s.writeCacheTTL); !inCache {
		if err := s.insert(operation); err != nil {
			s.operationNames.Delete(key)
			return err
		}
	}
	return nil
}

// insert writes the catalog row of operation unless it is new and its service
// is already at maxOperationsPerService rows. The lock keeps concurrent writers
// in this process from all passing the count before any of them inserts.
func (s *OperationNamesStorage) insert(operation dbmodel.Operation) error {
	lock := s.writeLock(operation.ServiceName)
	lock.Lock()
	defer lock.Unlock()

	stored, err := s.isStored(operation)
	if err != nil {
		return err
	}
	if !stored {
		count, err := s.countOperations(operation.ServiceName)
		if err != nil {
			return err
		}
		if count >= maxOperationsPerService {
			s.rejected.Inc(1)
			return fmt.Errorf("%w: the service already has %d operations",
				ErrOperationNotCataloged, maxOperationsPerService)
		}
	}
	// A stored row is written again so that its TTL is extended while the
	// operation is still in use.
	q := s.table.createWriteQuery(
		s.session.Query(s.table.insertStmt),
		operation.ServiceName,
		operation.SpanKind,
		operation.OperationName,
	)
	return s.metrics.Exec(q, s.logger)
}

func (s *OperationNamesStorage) writeLock(service string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(service)) // hash.Hash.Write never returns an error
	return &s.writeLocks[h.Sum32()%operationWriteLockStripes]
}

func (s *OperationNamesStorage) isStored(operation dbmodel.Operation) (bool, error) {
	iter := s.table.createWriteQuery(
		s.session.Query(s.table.lookupStmt),
		operation.ServiceName,
		operation.SpanKind,
		operation.OperationName,
	).Iter()
	var name string
	found := iter.Scan(&name)
	if err := iter.Close(); err != nil {
		return false, fmt.Errorf("error reading %s from storage: %w", s.table.tableName, err)
	}
	return found, nil
}

func (s *OperationNamesStorage) countOperations(service string) (int, error) {
	iter := s.session.Query(s.table.countStmt, service).Iter()
	var name string
	count := 0
	for count < maxOperationsPerService && iter.Scan(&name) {
		count++
	}
	if err := iter.Close(); err != nil {
		return 0, fmt.Errorf("error reading %s from storage: %w", s.table.tableName, err)
	}
	return count, nil
}

// GetOperations returns the operations of a service traced by Jaeger, at most
// maxOperationsPerService of them.
func (s *OperationNamesStorage) GetOperations(
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	return s.table.getOperations(s, query)
}

func tableExist(session cassandra.Session, tableName string) bool {
	query := session.Query(fmt.Sprintf(tableCheckStmt, tableName))
	err := query.Exec()
	return err == nil
}

func getOperationsV1(
	s *OperationNamesStorage,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	iter := s.session.Query(s.table.queryStmt, query.ServiceName).Iter()

	var operation string
	var operations []tracestore.Operation
	for len(operations) < maxOperationsPerService && iter.Scan(&operation) {
		operations = append(operations, tracestore.Operation{
			Name: operation,
		})
	}
	if err := iter.Close(); err != nil {
		err = fmt.Errorf("error reading operation_names from storage: %w", err)
		return nil, err
	}

	return operations, nil
}

func getOperationsV2(
	s *OperationNamesStorage,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	var casQuery cassandra.Query
	if query.SpanKind == "" {
		// Get operations for all spanKind
		casQuery = s.session.Query(s.table.queryStmt, query.ServiceName)
	} else {
		// Get operations for given spanKind
		casQuery = s.session.Query(s.table.queryByKindStmt, query.ServiceName, query.SpanKind)
	}
	iter := casQuery.Iter()

	var operationName string
	var spanKind string
	var operations []tracestore.Operation
	for len(operations) < maxOperationsPerService && iter.Scan(&spanKind, &operationName) {
		operations = append(operations, tracestore.Operation{
			Name:     operationName,
			SpanKind: spanKind,
		})
	}
	if err := iter.Close(); err != nil {
		err = fmt.Errorf("error reading %s from storage: %w", s.table.tableName, err)
		return nil, err
	}
	return operations, nil
}
