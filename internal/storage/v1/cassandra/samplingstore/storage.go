// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casmetrics "github.com/jaegertracing/jaeger/internal/storage/cassandra/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

const (
	buckets        = `(0,1,2,3,4,5,6,7,8,9)`
	constBucket    = 1
	constBucketStr = `1`

	insertThroughput       = `INSERT INTO operation_throughput(bucket, ts, throughput) VALUES (?, ?, ?) USING TTL %d`
	getThroughput          = `SELECT throughput FROM operation_throughput WHERE bucket IN ` + buckets + ` AND ts > ? AND ts <= ?`
	insertProbabilities    = `INSERT INTO sampling_probabilities(bucket, ts, hostname, probabilities) VALUES (?, ?, ?, ?) USING TTL %d`
	getLatestProbabilities = `SELECT probabilities FROM sampling_probabilities WHERE bucket = ` + constBucketStr + ` LIMIT 1`

	// defaultTTL matches the default trace_ttl of the Cassandra schema.
	defaultTTL = 48 * time.Hour

	// maxSnapshotEntries bounds the number of service/operation rows written to, or read
	// from, a single throughput or probabilities snapshot. Service and operation names
	// come from incoming spans, so without a bound a snapshot grows with every new name.
	maxSnapshotEntries = 10000
)

// probabilityAndQPS contains the sampling probability and measured qps for an operation.
type probabilityAndQPS struct {
	Probability float64
	QPS         float64
}

// serviceOperationData contains the sampling probabilities and measured qps for all operations in a service.
// ie [service][operation] = ProbabilityAndQPS
type serviceOperationData map[string]map[string]*probabilityAndQPS

type samplingStoreMetrics struct {
	operationThroughput *casmetrics.Table
	probabilities       *casmetrics.Table
}

// SamplingStore handles all insertions and queries for sampling data to and from Cassandra
type SamplingStore struct {
	session                 cassandra.Session
	metrics                 samplingStoreMetrics
	logger                  *zap.Logger
	insertThroughputStmt    string
	insertProbabilitiesStmt string
}

// Option configures a SamplingStore.
type Option func(*options)

type options struct {
	ttl time.Duration
}

// WithTTL sets the time-to-live of the snapshots the store writes.
// Values below one second are ignored and the default TTL is used.
func WithTTL(ttl time.Duration) Option {
	return func(o *options) {
		if ttl >= time.Second {
			o.ttl = ttl
		}
	}
}

// New creates a new cassandra sampling store.
func New(session cassandra.Session, factory metrics.Factory, logger *zap.Logger, opts ...Option) *SamplingStore {
	o := options{ttl: defaultTTL}
	for _, opt := range opts {
		opt(&o)
	}
	ttlSeconds := int64(o.ttl / time.Second)
	return &SamplingStore{
		session: session,
		metrics: samplingStoreMetrics{
			operationThroughput: casmetrics.NewTable(factory, "operation_throughput"),
			probabilities:       casmetrics.NewTable(factory, "probabilities"),
		},
		logger:                  logger,
		insertThroughputStmt:    fmt.Sprintf(insertThroughput, ttlSeconds),
		insertProbabilitiesStmt: fmt.Sprintf(insertProbabilities, ttlSeconds),
	}
}

// InsertThroughput implements samplingstore.Writer#InsertThroughput.
func (s *SamplingStore) InsertThroughput(throughput []*model.Throughput) error {
	if len(throughput) > maxSnapshotEntries {
		s.logger.Warn("throughput snapshot truncated to the busiest operations",
			zap.Int("operations", len(throughput)), zap.Int("limit", maxSnapshotEntries))
	}
	throughputStr := throughputToString(throughput)
	query := s.session.Query(s.insertThroughputStmt, generateRandomBucket(), gocql.TimeUUID(), throughputStr)
	return s.metrics.operationThroughput.Exec(query, s.logger)
}

// GetThroughput implements samplingstore.Reader#GetThroughput.
func (s *SamplingStore) GetThroughput(start, end time.Time) ([]*model.Throughput, error) {
	iter := s.session.Query(getThroughput, gocql.UUIDFromTime(start), gocql.UUIDFromTime(end)).Iter()
	var throughput []*model.Throughput
	var throughputStr string
	for iter.Scan(&throughputStr) {
		throughput = append(throughput, s.stringToThroughput(throughputStr)...)
	}
	if err := iter.Close(); err != nil {
		err = fmt.Errorf("error reading throughput from storage: %w", err)
		return nil, err
	}
	return throughput, nil
}

// InsertProbabilitiesAndQPS implements samplingstore.Writer#InsertProbabilitiesAndQPS.
func (s *SamplingStore) InsertProbabilitiesAndQPS(
	hostname string,
	probabilities model.ServiceOperationProbabilities,
	qps model.ServiceOperationQPS,
) error {
	if n := countOperations(probabilities); n > maxSnapshotEntries {
		s.logger.Warn("probabilities snapshot truncated to the busiest operations",
			zap.Int("operations", n), zap.Int("limit", maxSnapshotEntries))
	}
	probabilitiesAndQPSStr := probabilitiesAndQPSToString(probabilities, qps)
	query := s.session.Query(s.insertProbabilitiesStmt, constBucket, gocql.TimeUUID(), hostname, probabilitiesAndQPSStr)
	return s.metrics.probabilities.Exec(query, s.logger)
}

// GetLatestProbabilities implements samplingstore.Reader#GetLatestProbabilities.
func (s *SamplingStore) GetLatestProbabilities() (model.ServiceOperationProbabilities, error) {
	iter := s.session.Query(getLatestProbabilities).Iter()
	var probabilitiesStr string
	iter.Scan(&probabilitiesStr)
	if err := iter.Close(); err != nil {
		err = fmt.Errorf("error reading probabilities from storage: %w", err)
		return nil, err
	}
	return s.stringToProbabilities(probabilitiesStr), nil
}

// This is random enough for storage purposes
func generateRandomBucket() int64 {
	return time.Now().UnixNano() % 10
}

func countOperations(probabilities model.ServiceOperationProbabilities) int {
	n := 0
	for _, opProbabilities := range probabilities {
		n += len(opProbabilities)
	}
	return n
}

type probabilityEntry struct {
	service     string
	operation   string
	probability float64
	qps         float64
}

// probabilitiesAndQPSToString serializes at most maxSnapshotEntries operations,
// keeping those with the highest QPS.
func probabilitiesAndQPSToString(probabilities model.ServiceOperationProbabilities, qps model.ServiceOperationQPS) string {
	entries := make([]probabilityEntry, 0, countOperations(probabilities))
	for svc, opProbabilities := range probabilities {
		for op, probability := range opProbabilities {
			opQPS := 0.0
			if _, ok := qps[svc]; ok {
				opQPS = qps[svc][op]
			}
			entries = append(entries, probabilityEntry{service: svc, operation: op, probability: probability, qps: opQPS})
		}
	}
	if len(entries) > maxSnapshotEntries {
		slices.SortFunc(entries, func(a, b probabilityEntry) int {
			switch {
			case a.qps > b.qps:
				return -1
			case a.qps < b.qps:
				return 1
			}
			return compareNames(a.service, a.operation, b.service, b.operation)
		})
		entries = entries[:maxSnapshotEntries]
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	for _, e := range entries {
		_ = writer.Write([]string{
			e.service, e.operation, strconv.FormatFloat(e.probability, 'f', -1, 64),
			strconv.FormatFloat(e.qps, 'f', -1, 64),
		})
	}
	writer.Flush()
	return buf.String()
}

func compareNames(svcA, opA, svcB, opB string) int {
	if c := strings.Compare(svcA, svcB); c != 0 {
		return c
	}
	return strings.Compare(opA, opB)
}

func (s *SamplingStore) stringToProbabilitiesAndQPS(probabilitiesAndQPSStr string) serviceOperationData {
	probabilitiesAndQPS := make(serviceOperationData)
	appendFunc := s.appendProbabilityAndQPS(probabilitiesAndQPS)
	s.parseString(probabilitiesAndQPSStr, 4, appendFunc)
	return probabilitiesAndQPS
}

func (s *SamplingStore) stringToProbabilities(probabilitiesStr string) model.ServiceOperationProbabilities {
	probabilities := make(model.ServiceOperationProbabilities)
	appendFunc := s.appendProbability(probabilities)
	s.parseString(probabilitiesStr, 4, appendFunc)
	return probabilities
}

// throughputToString serializes at most maxSnapshotEntries operations,
// keeping those with the highest count.
func throughputToString(throughput []*model.Throughput) string {
	if len(throughput) > maxSnapshotEntries {
		throughput = slices.Clone(throughput)
		slices.SortFunc(throughput, func(a, b *model.Throughput) int {
			switch {
			case a.Count > b.Count:
				return -1
			case a.Count < b.Count:
				return 1
			}
			return compareNames(a.Service, a.Operation, b.Service, b.Operation)
		})
		throughput = throughput[:maxSnapshotEntries]
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	for _, t := range throughput {
		_ = writer.Write([]string{t.Service, t.Operation, strconv.Itoa(int(t.Count)), probabilitiesSetToString(t.Probabilities)})
	}
	writer.Flush()
	return buf.String()
}

func probabilitiesSetToString(probabilities map[string]struct{}) string {
	var buf bytes.Buffer
	for probability := range probabilities {
		buf.WriteString(probability)
		buf.WriteString(",")
	}
	return strings.TrimSuffix(buf.String(), ",")
}

func (s *SamplingStore) stringToThroughput(throughputStr string) []*model.Throughput {
	var throughput []*model.Throughput
	appendFunc := s.appendThroughput(&throughput)
	s.parseString(throughputStr, 4, appendFunc)
	return throughput
}

func (s *SamplingStore) appendProbabilityAndQPS(svcOpData serviceOperationData) func(csvFields []string) {
	return func(csvFields []string) {
		probability, err := strconv.ParseFloat(csvFields[2], 64)
		if err != nil {
			s.logger.Warn("probability cannot be parsed", zap.Any("entries", csvFields), zap.Error(err))
			return
		}
		qps, err := strconv.ParseFloat(csvFields[3], 64)
		if err != nil {
			s.logger.Warn("qps cannot be parsed", zap.Any("entries", csvFields), zap.Error(err))
			return
		}
		service := csvFields[0]
		operation := csvFields[1]
		if _, ok := svcOpData[service]; !ok {
			svcOpData[service] = make(map[string]*probabilityAndQPS)
		}
		svcOpData[service][operation] = &probabilityAndQPS{
			Probability: probability,
			QPS:         qps,
		}
	}
}

func (s *SamplingStore) appendProbability(probabilities model.ServiceOperationProbabilities) func(csvFields []string) {
	return func(csvFields []string) {
		probability, err := strconv.ParseFloat(csvFields[2], 64)
		if err != nil {
			s.logger.Warn("probability cannot be parsed", zap.Any("entries", csvFields), zap.Error(err))
			return
		}
		service := csvFields[0]
		operation := csvFields[1]
		if _, ok := probabilities[service]; !ok {
			probabilities[service] = make(map[string]float64)
		}
		probabilities[service][operation] = probability
	}
}

func (s *SamplingStore) appendThroughput(throughput *[]*model.Throughput) func(csvFields []string) {
	return func(csvFields []string) {
		count, err := strconv.Atoi(csvFields[2])
		if err != nil {
			s.logger.Warn("throughput count cannot be parsed", zap.Any("entries", csvFields), zap.Error(err))
			return
		}
		*throughput = append(*throughput, &model.Throughput{
			Service:       csvFields[0],
			Operation:     csvFields[1],
			Count:         int64(count),
			Probabilities: parseProbabilitiesSet(csvFields[3]),
		})
	}
}

func parseProbabilitiesSet(probabilitiesStr string) map[string]struct{} {
	ret := map[string]struct{}{}
	for probability := range strings.SplitSeq(probabilitiesStr, ",") {
		if probability != "" {
			ret[probability] = struct{}{}
		}
	}
	return ret
}

func (s *SamplingStore) parseString(str string, numColumns int, appendFunc func(csvFields []string)) {
	reader := csv.NewReader(strings.NewReader(str))
	for parsed := 0; ; parsed++ {
		if parsed == maxSnapshotEntries {
			s.logger.Warn("snapshot has more entries than the limit, ignoring the rest", zap.Int("limit", maxSnapshotEntries))
			break
		}
		csvFields, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.logger.Error("failed to read csv", zap.Error(err))
		}
		if len(csvFields) != numColumns {
			s.logger.Warn("incomplete throughput data", zap.Int("expected_columns", numColumns), zap.Any("entries", csvFields))
			continue
		}
		appendFunc(csvFields)
	}
}
