// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/dgraph-io/badger/v4"
	"golang.org/x/exp/maps"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
)

// Most of these errors are common with the ES and Cassandra backends. Each backend has slightly different validation rules.

var (
	// ErrServiceNameNotSet occurs when attempting to query with an empty service name
	ErrServiceNameNotSet = errors.New("service name must be set")

	// ErrStartTimeMinGreaterThanMax occurs when start time min is above start time max
	ErrStartTimeMinGreaterThanMax = errors.New("min start time is above max")

	// ErrDurationMinGreaterThanMax occurs when duration min is above duration max
	ErrDurationMinGreaterThanMax = errors.New("min duration is above max")

	// ErrMalformedRequestObject occurs when a request object is nil
	ErrMalformedRequestObject = errors.New("malformed request object")

	// ErrStartAndEndTimeNotSet occurs when start time and end time are not set
	ErrStartAndEndTimeNotSet = errors.New("start and end time must be set")

	// ErrUnableToFindTraceIDAggregation occurs when an aggregation query for TraceIDs fail.
	ErrUnableToFindTraceIDAggregation = errors.New("could not find aggregation of traceIDs")

	// ErrNotSupported during development, don't support every option - yet
	ErrNotSupported = errors.New("this query parameter is not supported yet")

	// ErrInternalConsistencyError indicates internal data consistency issue
	ErrInternalConsistencyError = errors.New("internal data consistency issue")
)

const (
	defaultNumTraces = 100
	sizeOfTraceID    = 16
	encodingTypeBits = 0x0F
)

// TraceReader reads traces from the local badger store
type TraceReader struct {
	store *badger.DB
	cache *CacheStore
}

// maxRejectedTraceIDs bounds the set of trace ids an index search remembers as not matching,
// so that a trace seen again in the driving index is usually not checked twice.
const maxRejectedTraceIDs = 1024

// executionPlan is internal structure to track the index filtering
type executionPlan struct {
	startTimeMin []byte
	startTimeMax []byte

	limit uint32

	// durationMin and durationMax are in microseconds and only apply when hasDuration is set
	hasDuration bool
	durationMin uint64
	durationMax uint64
}

func (plan *executionPlan) inTimeRange(timestamp []byte) bool {
	return bytes.Compare(timestamp, plan.startTimeMin) >= 0 && bytes.Compare(timestamp, plan.startTimeMax) <= 0
}

// spanDurationInRange decodes the span stored in item and reports whether its duration is in the plan's range
func (plan *executionPlan) spanDurationInRange(item *badger.Item) (bool, error) {
	var inRange bool
	err := item.Value(func(val []byte) error {
		sp, err := decodeValue(val, item.UserMeta()&encodingTypeBits)
		if err != nil {
			return err
		}
		duration := uint64(model.DurationAsMicroseconds(sp.Duration))
		inRange = duration >= plan.durationMin && duration <= plan.durationMax
		return nil
	})
	return inRange, err
}

// NewTraceReader returns a TraceReader with cache
func NewTraceReader(db *badger.DB, c *CacheStore, prefillCache bool) *TraceReader {
	reader := &TraceReader{
		store: db,
		cache: c,
	}
	if prefillCache {
		services := reader.preloadServices()
		for _, service := range services {
			reader.preloadOperations(service)
		}
	}
	return reader
}

func decodeValue(val []byte, encodeType byte) (*model.Span, error) {
	sp := model.Span{}
	switch encodeType {
	case jsonEncoding:
		if err := json.Unmarshal(val, &sp); err != nil {
			return nil, err
		}
	case protoEncoding:
		if err := sp.Unmarshal(val); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown encoding type: %#02x", encodeType)
	}
	return &sp, nil
}

// getTraces enriches TraceIDs to Traces
func (r *TraceReader) getTraces(traceIDs []model.TraceID) ([]*model.Trace, error) {
	// Get by PK
	traces := make([]*model.Trace, 0, len(traceIDs))
	prefixes := make([][]byte, 0, len(traceIDs))

	for _, traceID := range traceIDs {
		prefixes = append(prefixes, createPrimaryKeySeekPrefix(traceID))
	}

	err := r.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()

		for _, prefix := range prefixes {
			spans, err := loadSpans(it, prefix)
			if err != nil {
				return err
			}
			if len(spans) > 0 {
				traces = append(traces, &model.Trace{Spans: spans})
			}
		}
		return nil
	})

	return traces, err
}

// loadSpans reads every span stored under the primary key prefix of one trace
func loadSpans(it *badger.Iterator, prefix []byte) ([]*model.Span, error) {
	spans := make([]*model.Span, 0, 32) // reduce reallocation requirements by defining some initial length

	val := []byte{}
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		// Add value to the span store (decode from JSON / defined encoding first)
		// These are in the correct order because of the sorted nature
		item := it.Item()
		val, err := item.ValueCopy(val)
		if err != nil {
			return nil, err
		}

		sp, err := decodeValue(val, item.UserMeta()&encodingTypeBits)
		if err != nil {
			return nil, err
		}
		spans = append(spans, sp)
	}
	return spans, nil
}

// ScanTraces calls fn with every trace that has a span starting within [startTimeMin, startTimeMax].
// Traces are loaded one at a time, so the caller decides what to keep.
func (r *TraceReader) ScanTraces(startTimeMin, startTimeMax time.Time, fn func(*model.Trace) error) error {
	plan := &executionPlan{
		startTimeMin: encodeTimestamp(startTimeMin),
		startTimeMax: encodeTimestamp(startTimeMax),
	}
	return r.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		traceIt := txn.NewIterator(badger.DefaultIteratorOptions)
		defer traceIt.Close()

		startIndex := []byte{spanKeyPrefix}
		var visited model.TraceID
		hasVisited := false
		for it.Seek(startIndex); it.ValidForPrefix(startIndex); it.Next() {
			key := it.Item().Key()
			traceID := bytesToTraceID(key[1 : sizeOfTraceID+1])
			if hasVisited && traceID == visited {
				continue
			}
			if !plan.inTimeRange(key[sizeOfTraceID+1 : sizeOfTraceID+1+8]) {
				continue
			}
			visited, hasVisited = traceID, true

			spans, err := loadSpans(traceIt, createPrimaryKeySeekPrefix(traceID))
			if err != nil {
				return err
			}
			if err := fn(&model.Trace{Spans: spans}); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetTrace takes a traceID and returns a Trace associated with that traceID
func (r *TraceReader) GetTrace(_ context.Context, query spanstore.GetTraceParameters) (*model.Trace, error) {
	traces, err := r.getTraces([]model.TraceID{query.TraceID})
	if err != nil {
		return nil, err
	}
	if len(traces) == 0 {
		return nil, spanstore.ErrTraceNotFound
	}
	if len(traces) == 1 {
		return traces[0], nil
	}

	return nil, ErrInternalConsistencyError
}

// traceStart is a trace id with the start time of its first span in the searched window
type traceStart struct {
	traceID   model.TraceID
	startTime uint64
}

// oldestFirst is a min-heap on start time, which keeps the newest traces seen so far
type oldestFirst []traceStart

func (h oldestFirst) Len() int           { return len(h) }
func (h oldestFirst) Less(i, j int) bool { return h[i].startTime < h[j].startTime }
func (h oldestFirst) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *oldestFirst) Push(x any)        { *h = append(*h, x.(traceStart)) }
func (h *oldestFirst) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

// scanTimeRange returns the newest plan.limit Traces found between startTs and endTs
func (r *TraceReader) scanTimeRange(plan *executionPlan) ([]model.TraceID, error) {
	// We need to do a full table scan, but only the newest plan.limit traces are kept while scanning
	newest := make(oldestFirst, 0)
	keep := func(trace traceStart) {
		if uint64(len(newest)) < uint64(plan.limit) {
			heap.Push(&newest, trace)
		} else if len(newest) > 0 && trace.startTime > newest[0].startTime {
			newest[0] = trace
			heap.Fix(&newest, 0)
		}
	}

	err := r.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		var current traceStart
		started, inWindow, durationMatched := false, false, false
		for it.Seek([]byte{spanKeyPrefix}); it.ValidForPrefix([]byte{spanKeyPrefix}); it.Next() {
			item := it.Item()
			key := item.Key()

			traceID := bytesToTraceID(key[1 : sizeOfTraceID+1])
			if !started || traceID != current.traceID {
				if inWindow && durationMatched {
					keep(current)
				}
				current = traceStart{traceID: traceID}
				started, inWindow, durationMatched = true, false, !plan.hasDuration
			}

			timestamp := key[sizeOfTraceID+1 : sizeOfTraceID+1+8]
			if !plan.inTimeRange(timestamp) {
				continue
			}
			if !inWindow {
				inWindow = true
				current.startTime = binary.BigEndian.Uint64(timestamp)
			}
			if !durationMatched {
				matched, err := plan.spanDurationInRange(item)
				if err != nil {
					return err
				}
				durationMatched = matched
			}
		}
		if inWindow && durationMatched {
			keep(current)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// This sorts by timestamp to descending order
	slices.SortFunc(newest, func(a, b traceStart) int {
		return cmp.Compare(b.startTime, a.startTime)
	})
	traceIDs := make([]model.TraceID, len(newest))
	for i := range newest {
		traceIDs[i] = newest[i].traceID
	}
	return traceIDs, nil
}

func encodeTimestamp(t time.Time) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, model.TimeAsEpochMicroseconds(t))
	return b
}

func createPrimaryKeySeekPrefix(traceID model.TraceID) []byte {
	key := make([]byte, 1+sizeOfTraceID)
	key[0] = spanKeyPrefix
	pos := 1
	binary.BigEndian.PutUint64(key[pos:], traceID.High)
	pos += 8
	binary.BigEndian.PutUint64(key[pos:], traceID.Low)

	return key
}

// GetServices fetches the sorted service list that have not expired
func (r *TraceReader) GetServices(context.Context) ([]string, error) {
	return r.cache.GetServices()
}

// GetOperations fetches operations in the service and empty slice if service does not exists
func (r *TraceReader) GetOperations(
	_ context.Context,
	query tracestore.OperationQueryParams,
) ([]tracestore.Operation, error) {
	return r.cache.GetOperations(query.ServiceName)
}

// setQueryDefaults alters the query with defaults if certain parameters are not set
func setQueryDefaults(query *spanstore.TraceQueryParameters) {
	if query.NumTraces == 0 {
		query.NumTraces = defaultNumTraces
	}
}

// serviceQueries parses the query to index seeks which are unique index seeks
func serviceQueries(query *spanstore.TraceQueryParameters, indexSeeks [][]byte) [][]byte {
	if query.ServiceName != "" {
		indexSearchKey := make([]byte, 0, 64) // 64 is a magic guess
		tagQueryUsed := false
		for k, v := range query.Tags {
			tagSearch := []byte(query.ServiceName + k + v)
			tagSearchKey := make([]byte, 0, len(tagSearch)+1)
			tagSearchKey = append(tagSearchKey, tagIndexKey)
			tagSearchKey = append(tagSearchKey, tagSearch...)
			indexSeeks = append(indexSeeks, tagSearchKey)
			tagQueryUsed = true
		}

		if query.OperationName != "" {
			indexSearchKey = append(indexSearchKey, operationNameIndexKey)
			indexSearchKey = append(indexSearchKey, []byte(query.ServiceName+query.OperationName)...)
		} else if !tagQueryUsed { // Tag query already reduces the search set with a serviceName
			indexSearchKey = append(indexSearchKey, serviceNameIndexKey)
			indexSearchKey = append(indexSearchKey, []byte(query.ServiceName)...)
		}

		if len(indexSearchKey) > 0 {
			indexSeeks = append(indexSeeks, indexSearchKey)
		}
	}
	return indexSeeks
}

// indexSeeksToTraceIDs walks the first index seek newest first and keeps each trace that also matches
// the remaining index seeks and the duration range, until plan.limit traces have been found.
func (r *TraceReader) indexSeeksToTraceIDs(plan *executionPlan, indexSeeks [][]byte) ([]model.TraceID, error) {
	traceIDs := make([]model.TraceID, 0)
	found := make(map[model.TraceID]struct{})
	var rejected map[model.TraceID]struct{}

	err := r.store.View(func(txn *badger.Txn) error {
		matcher := &traceMatcher{txn: txn, plan: plan, indexSeeks: indexSeeks[1:]}
		defer matcher.close()

		return scanIndexKeys(txn, indexSeeks[0], plan, func(traceID model.TraceID) (bool, error) {
			if _, ok := found[traceID]; ok {
				return true, nil
			}
			if _, ok := rejected[traceID]; ok {
				return true, nil
			}
			matched, err := matcher.matches(traceID)
			if err != nil {
				return false, err
			}
			if !matched {
				if rejected == nil || len(rejected) >= maxRejectedTraceIDs {
					rejected = make(map[model.TraceID]struct{})
				}
				rejected[traceID] = struct{}{}
				return true, nil
			}
			found[traceID] = struct{}{}
			traceIDs = append(traceIDs, traceID)
			return uint64(len(traceIDs)) < uint64(plan.limit), nil
		})
	})
	if err != nil {
		return nil, err
	}
	return traceIDs, nil
}

// traceMatcher checks a single trace against the index seeks and duration range of a plan.
// A trace matches an index seek when one of its spans starting within the plan's time range
// has that index key, which is the same entry the index scan would have found.
type traceMatcher struct {
	txn        *badger.Txn
	plan       *executionPlan
	indexSeeks [][]byte

	it        *badger.Iterator
	satisfied []bool
	indexKey  []byte
}

func (m *traceMatcher) close() {
	if m.it != nil {
		m.it.Close()
	}
}

func (m *traceMatcher) matches(traceID model.TraceID) (bool, error) {
	if len(m.indexSeeks) == 0 && !m.plan.hasDuration {
		return true, nil
	}
	if m.it == nil {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		m.it = m.txn.NewIterator(opts)
		m.satisfied = make([]bool, len(m.indexSeeks))
	}
	clear(m.satisfied)
	remaining := len(m.indexSeeks)
	durationPending := m.plan.hasDuration

	prefix := createPrimaryKeySeekPrefix(traceID)
	for m.it.Seek(prefix); m.it.ValidForPrefix(prefix); m.it.Next() {
		item := m.it.Item()
		timestamp := item.Key()[sizeOfTraceID+1 : sizeOfTraceID+1+8]
		if !m.plan.inTimeRange(timestamp) {
			continue
		}
		for i, indexSeek := range m.indexSeeks {
			if m.satisfied[i] {
				continue
			}
			exists, err := m.hasIndexKey(indexSeek, timestamp, traceID)
			if err != nil {
				return false, err
			}
			if exists {
				m.satisfied[i] = true
				remaining--
			}
		}
		if durationPending {
			inRange, err := m.plan.spanDurationInRange(item)
			if err != nil {
				return false, err
			}
			durationPending = !inRange
		}
		if remaining == 0 && !durationPending {
			return true, nil
		}
	}
	return false, nil
}

// hasIndexKey looks up the index key the writer creates for indexSeek, a span start time and a trace id
func (m *traceMatcher) hasIndexKey(indexSeek []byte, timestamp []byte, traceID model.TraceID) (bool, error) {
	m.indexKey = append(m.indexKey[:0], indexSeek...)
	m.indexKey = append(m.indexKey, timestamp...)
	m.indexKey = binary.BigEndian.AppendUint64(m.indexKey, traceID.High)
	m.indexKey = binary.BigEndian.AppendUint64(m.indexKey, traceID.Low)
	_, err := m.txn.Get(m.indexKey)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

func bytesToTraceID(key []byte) model.TraceID {
	return model.TraceID{
		High: binary.BigEndian.Uint64(key[:8]),
		Low:  binary.BigEndian.Uint64(key[8:sizeOfTraceID]),
	}
}

// FindTraces retrieves traces that match the traceQuery
func (r *TraceReader) FindTraces(ctx context.Context, query *spanstore.TraceQueryParameters) ([]*model.Trace, error) {
	keys, err := r.FindTraceIDs(ctx, query)
	if err != nil {
		return nil, err
	}

	return r.getTraces(keys)
}

// FindTraceIDs retrieves only the TraceIDs that match the traceQuery, but not the trace data
func (r *TraceReader) FindTraceIDs(_ context.Context, query *spanstore.TraceQueryParameters) ([]model.TraceID, error) {
	// Validate and set query defaults which were not defined
	if err := validateQuery(query); err != nil {
		return nil, err
	}

	setQueryDefaults(query)

	// Find matches using indexes that are using service as part of the key
	indexSeeks := make([][]byte, 0, 1)
	indexSeeks = serviceQueries(query, indexSeeks)

	plan := &executionPlan{
		startTimeMin: encodeTimestamp(query.StartTimeMin),
		startTimeMax: encodeTimestamp(query.StartTimeMax),
		limit:        query.NumTraces,
	}

	if query.DurationMax != 0 || query.DurationMin != 0 {
		plan.hasDuration = true
		plan.durationMin = uint64(model.DurationAsMicroseconds(query.DurationMin))
		plan.durationMax = uint64(model.DurationAsMicroseconds(query.DurationMax))
		if query.DurationMax == 0 {
			// Set MAX to infinite, if Min is missing, 0 is a fine search result for us
			plan.durationMax = math.MaxUint64
		}
	}

	if len(indexSeeks) > 0 {
		return r.indexSeeksToTraceIDs(plan, indexSeeks)
	}

	return r.scanTimeRange(plan)
}

// validateQuery returns an error if certain restrictions are not met
func validateQuery(p *spanstore.TraceQueryParameters) error {
	if p == nil {
		return ErrMalformedRequestObject
	}
	if p.ServiceName == "" && len(p.Tags) > 0 {
		return ErrServiceNameNotSet
	}
	if p.ServiceName == "" && p.OperationName != "" {
		return ErrServiceNameNotSet
	}
	if p.StartTimeMin.IsZero() || p.StartTimeMax.IsZero() {
		return ErrStartAndEndTimeNotSet
	}
	if !p.StartTimeMax.IsZero() && p.StartTimeMax.Before(p.StartTimeMin) {
		return ErrStartTimeMinGreaterThanMax
	}
	if p.DurationMin != 0 && p.DurationMax != 0 && p.DurationMin > p.DurationMax {
		return ErrDurationMinGreaterThanMax
	}
	return nil
}

// scanIndexKeys scans the time range for index keys matching the given prefix, newest first, and calls
// fn with the trace id of each one until fn returns false.
func scanIndexKeys(txn *badger.Txn, indexKeyValue []byte, plan *executionPlan, fn func(model.TraceID) (bool, error)) error {
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false // Don't fetch values since we're only interested in the keys
	opts.Reverse = true
	it := txn.NewIterator(opts)
	defer it.Close()

	// Create starting point for sorted index scan
	startIndex := make([]byte, len(indexKeyValue)+8+1)
	startIndex[len(startIndex)-1] = 0xFF
	copy(startIndex, indexKeyValue)
	copy(startIndex[len(indexKeyValue):], plan.startTimeMax)

	for it.Seek(startIndex); scanFunction(it, indexKeyValue, plan.startTimeMin); it.Next() {
		key := it.Item().Key()

		// ScanFunction is a prefix scanning (since we could have for example service1 & service12)
		// Now we need to match only the exact key if we want to add it
		timestampStartIndex := len(key) - (sizeOfTraceID + 8) // timestamp is stored with 8 bytes
		if bytes.Equal(indexKeyValue, key[:timestampStartIndex]) {
			more, err := fn(bytesToTraceID(key[len(key)-sizeOfTraceID:]))
			if err != nil || !more {
				return err
			}
		}
	}
	return nil
}

// scanFunction compares the index name as well as the time range in the index key
func scanFunction(it *badger.Iterator, indexPrefix []byte, timeBytesEnd []byte) bool {
	if it.Valid() {
		// We can't use the indexPrefix length, because we might have the same prefixValue for non-matching cases also
		timestampStartIndex := len(it.Item().Key()) - (sizeOfTraceID + 8) // timestamp is stored with 8 bytes
		timestamp := it.Item().Key()[timestampStartIndex : timestampStartIndex+8]
		timestampInRange := bytes.Compare(timeBytesEnd, timestamp) <= 0

		// Check length as well to prevent theoretical case where timestamp might match with wrong index key
		if len(it.Item().Key()) != len(indexPrefix)+24 {
			return false
		}

		return bytes.HasPrefix(it.Item().Key()[:timestampStartIndex], indexPrefix) && timestampInRange
	}
	return false
}

// preloadServices fills the cache with services after extracting from badger
func (r *TraceReader) preloadServices() []string {
	services := map[string]struct{}{}
	r.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()

		serviceKey := []byte{serviceNameIndexKey}

		// Seek all the services first
		for it.Seek(serviceKey); it.ValidForPrefix(serviceKey); it.Next() {
			timestampStartIndex := len(it.Item().Key()) - (sizeOfTraceID + 8) // 8 = sizeof(uint64)
			serviceName := string(it.Item().Key()[len(serviceKey):timestampStartIndex])
			keyTTL := it.Item().ExpiresAt()
			services[serviceName] = struct{}{}
			r.cache.AddService(serviceName, keyTTL)
		}
		return nil
	})
	return maps.Keys(services)
}

// preloadOperations extract all operations for a specified service
func (r *TraceReader) preloadOperations(service string) {
	r.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()

		serviceKey := make([]byte, len(service)+1)
		serviceKey[0] = operationNameIndexKey
		copy(serviceKey[1:], service)

		// Seek all the services first
		for it.Seek(serviceKey); it.ValidForPrefix(serviceKey); it.Next() {
			timestampStartIndex := len(it.Item().Key()) - (sizeOfTraceID + 8) // 8 = sizeof(uint64)
			operationName := string(it.Item().Key()[len(serviceKey):timestampStartIndex])
			keyTTL := it.Item().ExpiresAt()
			r.cache.AddOperation(service, operationName, keyTTL)
		}
		return nil
	})
}
