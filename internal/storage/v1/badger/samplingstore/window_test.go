// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package samplingstore

import (
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	jaegermodel "github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

// TestGetThroughputDecodesOnlyTheRequestedWindow writes one valid snapshot inside
// the caller's window and corrupt snapshots on either side of it. Decoding every
// stored snapshot fails the read. A reader that seeks to the window and stops at
// its end returns the in-window snapshot.
func TestGetThroughputDecodesOnlyTheRequestedWindow(t *testing.T) {
	runWithBadger(t, func(t *testing.T, store *SamplingStore) {
		start := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
		end := start.Add(2 * time.Hour)
		inside := start.Add(time.Hour)
		want := []*model.Throughput{{
			Service:   "inside-svc",
			Operation: "inside-op",
			Count:     3,
		}}
		payload, err := json.Marshal(want)
		require.NoError(t, err)

		putRawSamplingEntry(t, store.store, throughputKeyPrefix, start.Add(-time.Minute), []byte("not-json"))
		putRawSamplingEntry(t, store.store, throughputKeyPrefix, inside, payload)
		putRawSamplingEntry(t, store.store, throughputKeyPrefix, end.Add(time.Minute), []byte("also-not-json"))

		got, err := store.GetThroughput(start, end)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

// TestGetLatestProbabilitiesDecodesOnlyTheNewestSnapshot stores a corrupt
// probability snapshot and a newer valid one. Walking every probability key
// fails on the corrupt value. Reading the newest key returns its probabilities.
func TestGetLatestProbabilitiesDecodesOnlyTheNewestSnapshot(t *testing.T) {
	runWithBadger(t, func(t *testing.T, store *SamplingStore) {
		now := time.Now().Truncate(time.Microsecond)
		want := model.ServiceOperationProbabilities{"latest-svc": {"latest-op": 0.25}}
		payload, err := json.Marshal(ProbabilitiesAndQPS{
			Hostname:      "leader",
			Probabilities: want,
			QPS:           model.ServiceOperationQPS{"latest-svc": {"latest-op": 4}},
		})
		require.NoError(t, err)

		putRawSamplingEntry(t, store.store, probabilitiesKeyPrefix, now.Add(-time.Hour), []byte("not-json"))
		putRawSamplingEntry(t, store.store, probabilitiesKeyPrefix, now, payload)

		got, err := store.GetLatestProbabilities()
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func putRawSamplingEntry(t *testing.T, db *badger.DB, prefix byte, ts time.Time, val []byte) {
	t.Helper()
	key := make([]byte, 16)
	key[0] = prefix
	binary.BigEndian.PutUint64(key[1:], uint64(jaegermodel.TimeAsEpochMicroseconds(ts)))
	require.NoError(t, db.Update(func(txn *badger.Txn) error {
		return txn.SetEntry(&badger.Entry{Key: key, Value: val})
	}))
}
