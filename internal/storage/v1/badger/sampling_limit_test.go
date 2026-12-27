// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package badger

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	epmocks "github.com/jaegertracing/jaeger/internal/leaderelection/mocks"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy/adaptive"
	samplemodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

const (
	// Prefixes written by internal/storage/v1/badger/samplingstore.
	throughputKeyPrefix    byte = 0x08
	probabilitiesKeyPrefix byte = 0x09
)

// TestCreateSamplingStoreHonorsBucketLimitAndExpiry inserts more throughput and
// probability snapshots than the bucket limit. The factory must keep at most
// that many of each, and every retained entry must expire after
// maxBuckets minutes (the default adaptive calculation interval times the limit).
func TestCreateSamplingStoreHonorsBucketLimitAndExpiry(t *testing.T) {
	f := openEphemeralFactory(t)
	const maxBuckets = 2
	store, err := f.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	const extra = 3
	for i := range maxBuckets + extra {
		require.NoError(t, store.InsertThroughput([]*samplemodel.Throughput{{
			Service:   fmt.Sprintf("svc-%d", i),
			Operation: "op",
			Count:     int64(i + 1),
		}}))
		require.NoError(t, store.InsertProbabilitiesAndQPS(
			fmt.Sprintf("host-%d", i),
			samplemodel.ServiceOperationProbabilities{fmt.Sprintf("svc-%d", i): {"op": 0.1}},
			samplemodel.ServiceOperationQPS{fmt.Sprintf("svc-%d", i): {"op": 1}},
		))
		time.Sleep(2 * time.Millisecond)
	}

	throughput := readPrefix(t, f.store, throughputKeyPrefix)
	probabilities := readPrefix(t, f.store, probabilitiesKeyPrefix)
	require.Len(t, throughput, maxBuckets, "throughput snapshots kept beyond the bucket limit")
	require.Len(t, probabilities, maxBuckets, "probability snapshots kept beyond the bucket limit")
	assertExpiryWithinBucketWindow(t, append(throughput, probabilities...), maxBuckets)

	services := servicesInThroughput(t, throughput)
	require.ElementsMatch(t, []string{"svc-3", "svc-4"}, services)
	hosts := hostnamesInProbabilities(t, probabilities)
	require.ElementsMatch(t, []string{"host-3", "host-4"}, hosts)
}

// TestRootSpanTrafficRetainsOnlyBucketLimit drives the adaptive aggregator the
// collector uses for root spans. Each calculation writes a snapshot. The Badger
// store must not keep more snapshots than the bucket limit it was created with,
// and those snapshots must expire.
func TestRootSpanTrafficRetainsOnlyBucketLimit(t *testing.T) {
	f := openEphemeralFactory(t)
	const maxBuckets = 2
	store, err := f.CreateSamplingStore(maxBuckets)
	require.NoError(t, err)

	opts := adaptive.DefaultOptions()
	opts.CalculationInterval = 20 * time.Millisecond
	opts.AggregationBuckets = maxBuckets
	opts.BucketsForCalculation = 1
	opts.Delay = 0

	participant := &epmocks.ElectionParticipant{}
	participant.On("IsLeader").Return(true)
	agg, err := adaptive.NewAggregator(opts, zap.NewNop(), metrics.NullFactory, participant, store)
	require.NoError(t, err)
	agg.Start()

	const spans = 6
	for i := range spans {
		agg.HandleRootSpan(&model.Span{
			OperationName: fmt.Sprintf("op-%d", i),
			Process:       &model.Process{ServiceName: fmt.Sprintf("root-svc-%d", i)},
			Tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
				model.String("sampler.param", "0.5"),
			},
		})
		time.Sleep(opts.CalculationInterval + 15*time.Millisecond)
	}
	require.NoError(t, agg.Close())

	throughput := readPrefix(t, f.store, throughputKeyPrefix)
	require.LessOrEqual(t, len(throughput), maxBuckets, "root-span snapshots kept beyond the bucket limit")
	require.NotEmpty(t, throughput, "root spans did not produce a sampling snapshot")
	assertExpiryWithinBucketWindow(t, throughput, maxBuckets)

	probabilities := readPrefix(t, f.store, probabilitiesKeyPrefix)
	require.LessOrEqual(t, len(probabilities), maxBuckets, "probability snapshots kept beyond the bucket limit")
	require.NotEmpty(t, probabilities, "leader did not persist a probability snapshot")
	assertExpiryWithinBucketWindow(t, probabilities, maxBuckets)
}

func openEphemeralFactory(t *testing.T) *Factory {
	t.Helper()
	f := NewFactory()
	f.Config.Ephemeral = true
	require.NoError(t, f.Initialize(metrics.NullFactory, zap.NewNop()))
	t.Cleanup(func() {
		require.NoError(t, f.Close())
	})
	return f
}

type samplingEntry struct {
	expiresAt uint64
	value     []byte
}

func readPrefix(t *testing.T, db *badger.DB, prefix byte) []samplingEntry {
	t.Helper()
	var entries []samplingEntry
	require.NoError(t, db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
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
	// Default adaptive calculation interval is one minute. Expiry is that
	// interval times the bucket limit, measured from the write.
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
