// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package badger

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	dgraph "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	samplemodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	v1badger "github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/telemetry"
)

const (
	throughputKeyPrefix    byte = 0x08
	probabilitiesKeyPrefix byte = 0x09
)

// TestV2CreateSamplingStoreHonorsBucketLimitAndExpiry covers the factory the
// storage extension builds for a Badger backend. It delegates to the v1
// factory, which must apply the same bucket limit and expiry.
func TestV2CreateSamplingStoreHonorsBucketLimitAndExpiry(t *testing.T) {
	dir := t.TempDir()
	cfg := *v1badger.DefaultConfig()
	cfg.Ephemeral = false
	cfg.SyncWrites = true
	cfg.Directories.Keys = dir
	cfg.Directories.Values = dir

	f, err := NewFactory(cfg, telemetry.NoopSettings())
	require.NoError(t, err)

	const maxBuckets = 2
	store, err := f.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	const extra = 3
	for i := range maxBuckets + extra {
		require.NoError(t, store.InsertThroughput([]*samplemodel.Throughput{{
			Service:   fmt.Sprintf("v2-svc-%d", i),
			Operation: "op",
			Count:     int64(i + 1),
		}}))
		require.NoError(t, store.InsertProbabilitiesAndQPS(
			fmt.Sprintf("v2-host-%d", i),
			samplemodel.ServiceOperationProbabilities{fmt.Sprintf("v2-svc-%d", i): {"op": 0.2}},
			samplemodel.ServiceOperationQPS{fmt.Sprintf("v2-svc-%d", i): {"op": 1}},
		))
		time.Sleep(2 * time.Millisecond)
	}
	require.NoError(t, f.Close())

	throughput := readPrefix(t, dir, throughputKeyPrefix)
	probabilities := readPrefix(t, dir, probabilitiesKeyPrefix)
	require.Len(t, throughput, maxBuckets, "throughput snapshots kept beyond the bucket limit")
	require.Len(t, probabilities, maxBuckets, "probability snapshots kept beyond the bucket limit")
	assertExpiryWithinBucketWindow(t, append(throughput, probabilities...), maxBuckets)

	require.ElementsMatch(t, []string{"v2-svc-3", "v2-svc-4"}, servicesInThroughput(t, throughput))
	require.ElementsMatch(t, []string{"v2-host-3", "v2-host-4"}, hostnamesInProbabilities(t, probabilities))
}

type samplingEntry struct {
	expiresAt uint64
	value     []byte
}

func readPrefix(t *testing.T, dir string, prefix byte) []samplingEntry {
	t.Helper()
	opts := dgraph.DefaultOptions(dir).WithReadOnly(true)
	db, err := dgraph.Open(opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	var entries []samplingEntry
	require.NoError(t, db.View(func(txn *dgraph.Txn) error {
		it := txn.NewIterator(dgraph.DefaultIteratorOptions)
		defer it.Close()
		p := []byte{prefix}
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			item := it.Item()
			val, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			entries = append(entries, samplingEntry{expiresAt: item.ExpiresAt(), value: val})
		}
		return nil
	}))
	return entries
}

func assertExpiryWithinBucketWindow(t *testing.T, entries []samplingEntry, maxBuckets int) {
	t.Helper()
	window := time.Duration(maxBuckets) * time.Minute
	low := uint64(time.Now().Add(window - 5*time.Second).Unix())
	high := uint64(time.Now().Add(window + 5*time.Second).Unix())
	for _, entry := range entries {
		require.GreaterOrEqual(t, entry.expiresAt, low, "sampling entry expiry %d is outside [%d, %d]", entry.expiresAt, low, high)
		require.LessOrEqual(t, entry.expiresAt, high, "sampling entry expiry %d is outside [%d, %d]", entry.expiresAt, low, high)
	}
}

func servicesInThroughput(t *testing.T, entries []samplingEntry) []string {
	t.Helper()
	var services []string
	for _, entry := range entries {
		var rows []*samplemodel.Throughput
		require.NoError(t, json.Unmarshal(entry.value, &rows))
		for _, row := range rows {
			services = append(services, row.Service)
		}
	}
	return services
}

func hostnamesInProbabilities(t *testing.T, entries []samplingEntry) []string {
	t.Helper()
	var hosts []string
	for _, entry := range entries {
		var row struct {
			Hostname string
		}
		require.NoError(t, json.Unmarshal(entry.value, &row))
		hosts = append(hosts, row.Hostname)
	}
	return hosts
}
