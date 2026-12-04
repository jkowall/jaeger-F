// Copyright (c) 2023 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/dgraph-io/badger/v4"

	jaegermodel "github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

const (
	throughputKeyPrefix    byte = 0x08
	probabilitiesKeyPrefix byte = 0x09

	keyLength = 16

	// defaultCalculationInterval matches the default adaptive sampling calculation
	// interval. It is the shortest interval assumed between two writes of the same
	// kind when computing entry expiry.
	defaultCalculationInterval = time.Minute
)

type SamplingStore struct {
	store      *badger.DB
	maxBuckets int
}

type ProbabilitiesAndQPS struct {
	Hostname      string
	Probabilities model.ServiceOperationProbabilities
	QPS           model.ServiceOperationQPS
}

// NewSamplingStore creates a SamplingStore that retains at most maxBuckets
// throughput snapshots and maxBuckets probability snapshots. Each snapshot
// expires after maxBuckets calculation intervals.
func NewSamplingStore(db *badger.DB, maxBuckets int) *SamplingStore {
	return &SamplingStore{
		store:      db,
		maxBuckets: max(maxBuckets, 1),
	}
}

func (s *SamplingStore) InsertThroughput(throughput []*model.Throughput) error {
	bb, err := json.Marshal(throughput)
	if err != nil {
		return err
	}
	return s.insert(throughputKeyPrefix, bb)
}

func (s *SamplingStore) GetThroughput(start, end time.Time) ([]*model.Throughput, error) {
	var retSlice []*model.Throughput
	prefix := []byte{throughputKeyPrefix}

	err := s.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = prefix
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek(seekKey(throughputKeyPrefix, start)); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			t, err := keyTime(item.Key())
			if err != nil {
				return err
			}
			if t.After(end) {
				break
			}
			if !t.After(start) {
				continue
			}
			val, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			throughputs, err := decodeThroughputValue(val)
			if err != nil {
				return err
			}
			retSlice = append(retSlice, throughputs...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return retSlice, nil
}

func (s *SamplingStore) InsertProbabilitiesAndQPS(hostname string,
	probabilities model.ServiceOperationProbabilities,
	qps model.ServiceOperationQPS,
) error {
	bb, err := json.Marshal(ProbabilitiesAndQPS{
		Hostname:      hostname,
		Probabilities: probabilities,
		QPS:           qps,
	})
	if err != nil {
		return err
	}
	return s.insert(probabilitiesKeyPrefix, bb)
}

// GetLatestProbabilities implements samplingstore.Reader#GetLatestProbabilities.
func (s *SamplingStore) GetLatestProbabilities() (model.ServiceOperationProbabilities, error) {
	var retVal model.ServiceOperationProbabilities

	err := s.store.View(func(txn *badger.Txn) error {
		key, val, err := newestEntry(txn, probabilitiesKeyPrefix, true)
		if err != nil || key == nil {
			return err
		}
		unMarshalProbabilities, err := decodeProbabilitiesValue(val)
		if err != nil {
			return err
		}
		retVal = unMarshalProbabilities.Probabilities
		return nil
	})
	if err != nil {
		return nil, err
	}
	return retVal, nil
}

// insert writes value under a new key for prefix with an expiry of maxBuckets
// write intervals, then deletes all but the newest maxBuckets keys for prefix.
func (s *SamplingStore) insert(prefix byte, value []byte) error {
	now := time.Now()
	key := createKey(prefix, now)
	err := s.store.Update(func(txn *badger.Txn) error {
		interval := defaultCalculationInterval
		prev, _, err := newestEntry(txn, prefix, false)
		if err != nil {
			return err
		}
		if prev != nil {
			prevTime, err := keyTime(prev)
			if err != nil {
				return err
			}
			interval = max(interval, now.Sub(prevTime))
		}
		return txn.SetEntry(badger.NewEntry(key, value).WithTTL(s.ttl(interval)))
	})
	if err != nil {
		return err
	}
	if err := s.pruneOldEntries(prefix); err != nil {
		return fmt.Errorf("failed to delete old sampling entries: %w", err)
	}
	return nil
}

func (s *SamplingStore) ttl(interval time.Duration) time.Duration {
	if interval > time.Duration(math.MaxInt64)/time.Duration(s.maxBuckets) {
		return time.Duration(math.MaxInt64)
	}
	return interval * time.Duration(s.maxBuckets)
}

func (s *SamplingStore) pruneOldEntries(prefix byte) error {
	wb := s.store.NewWriteBatch()
	defer wb.Cancel()

	err := s.store.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte{prefix}
		opts.PrefetchValues = false
		opts.Reverse = true
		it := txn.NewIterator(opts)
		defer it.Close()

		kept := 0
		for it.Seek(lastKeyForPrefix(prefix)); it.ValidForPrefix(opts.Prefix); it.Next() {
			if kept < s.maxBuckets {
				kept++
				continue
			}
			if err := wb.Delete(it.Item().KeyCopy(nil)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return wb.Flush()
}

// newestEntry returns a copy of the largest key for prefix and, if withValue is
// set, of its value. The key is nil if there is no entry for prefix.
func newestEntry(txn *badger.Txn, prefix byte, withValue bool) (key []byte, val []byte, err error) {
	opts := badger.DefaultIteratorOptions
	opts.Prefix = []byte{prefix}
	opts.PrefetchValues = false
	opts.Reverse = true
	it := txn.NewIterator(opts)
	defer it.Close()

	it.Seek(lastKeyForPrefix(prefix))
	if !it.ValidForPrefix(opts.Prefix) {
		return nil, nil, nil
	}
	item := it.Item()
	if withValue {
		if val, err = item.ValueCopy(nil); err != nil {
			return nil, nil, err
		}
	}
	return item.KeyCopy(nil), val, nil
}

// lastKeyForPrefix returns a key that sorts after every sampling key with prefix.
func lastKeyForPrefix(prefix byte) []byte {
	key := bytes.Repeat([]byte{0xFF}, keyLength+1)
	key[0] = prefix
	return key
}

// seekKey returns the first key for prefix whose timestamp is not before t.
func seekKey(prefix byte, t time.Time) []byte {
	if t.Before(time.UnixMicro(0)) {
		return []byte{prefix}
	}
	return createKey(prefix, t)
}

func createKey(prefix byte, t time.Time) []byte {
	key := make([]byte, keyLength)
	key[0] = prefix
	binary.BigEndian.PutUint64(key[1:], jaegermodel.TimeAsEpochMicroseconds(t))
	return key
}

func keyTime(key []byte) (time.Time, error) {
	if len(key) < 9 {
		return time.Time{}, fmt.Errorf("invalid sampling key length %d", len(key))
	}
	return initalStartTime(key[1:9])
}

func decodeThroughputValue(val []byte) ([]*model.Throughput, error) {
	var throughput []*model.Throughput

	err := json.Unmarshal(val, &throughput)
	if err != nil {
		return nil, err
	}
	return throughput, err
}

func decodeProbabilitiesValue(val []byte) (ProbabilitiesAndQPS, error) {
	var probabilities ProbabilitiesAndQPS

	err := json.Unmarshal(val, &probabilities)
	if err != nil {
		return ProbabilitiesAndQPS{}, err
	}
	return probabilities, nil
}

func initalStartTime(timeBytes []byte) (time.Time, error) {
	var usec int64

	buf := bytes.NewReader(timeBytes)

	if err := binary.Read(buf, binary.BigEndian, &usec); err != nil {
		return time.Time{}, err
	}

	t := time.UnixMicro(usec)
	return t, nil
}
