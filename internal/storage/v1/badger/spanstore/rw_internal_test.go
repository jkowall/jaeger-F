// Copyright (c) 2019 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"container/heap"
	"context"
	"errors"
	"math/rand"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/spanstore"
)

func TestEncodingTypes(t *testing.T) {
	t.Parallel()
	// JSON encoding
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)

		sw.encodingType = jsonEncoding
		err := sw.WriteSpan(context.Background(), &testSpan)
		require.NoError(t, err)

		tr, err := rw.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{Low: 0, High: 1}})
		require.NoError(t, err)
		assert.Len(t, tr.Spans, 1)
	})

	// Unknown encoding write
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		// rw := NewTraceReader(store, cache)

		sw.encodingType = 0x04
		err := sw.WriteSpan(context.Background(), &testSpan)
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})

	// Unknown encoding reader
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()

		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)

		err := sw.WriteSpan(context.Background(), &testSpan)
		require.NoError(t, err)

		startTime := model.TimeAsEpochMicroseconds(testSpan.StartTime)

		key, _, _ := createTraceKV(&testSpan, protoEncoding, startTime)
		e := &badger.Entry{
			Key:       key,
			ExpiresAt: uint64(time.Now().Add(1 * time.Hour).Unix()),
		}
		e.UserMeta = byte(0x04)

		store.Update(func(txn *badger.Txn) error {
			txn.SetEntry(e)
			return nil
		})

		_, err = rw.GetTrace(context.Background(), spanstore.GetTraceParameters{TraceID: model.TraceID{Low: 0, High: 1}})
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})
}

func TestDecodeErrorReturns(t *testing.T) {
	t.Parallel()
	garbage := []byte{0x08}

	_, err := decodeValue(garbage, protoEncoding)
	require.Error(t, err)

	_, err = decodeValue(garbage, jsonEncoding)
	require.Error(t, err)
}

func TestDuplicateTraceIDDetection(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		testSpan := createDummySpan()
		cache := NewCacheStore(store, time.Duration(1*time.Hour))
		sw := NewSpanWriter(store, cache, time.Duration(1*time.Hour))
		rw := NewTraceReader(store, cache, true)
		origStartTime := testSpan.StartTime

		traceCount := 128
		for range traceCount {
			testSpan.TraceID.Low = rand.Uint64()
			for range 32 {
				testSpan.SpanID = model.SpanID(rand.Uint64())
				testSpan.StartTime = origStartTime.Add(time.Duration(rand.Int31n(8000)) * time.Millisecond)
				err := sw.WriteSpan(context.Background(), &testSpan)
				require.NoError(t, err)
			}
		}

		traces, err := rw.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:  "service",
			NumTraces:    256, // Default is 100, we want to fetch more than there should be
			StartTimeMax: time.Now().Add(time.Hour),
			StartTimeMin: testSpan.StartTime.Add(-1 * time.Hour),
		})

		require.NoError(t, err)
		assert.Len(t, traces, 128)
	})
}

func createDummySpan() model.Span {
	tid := time.Now()

	dummyKv := []model.KeyValue{
		{
			Key:   "key",
			VType: model.StringType,
			VStr:  "value",
		},
	}

	testSpan := model.Span{
		TraceID: model.TraceID{
			Low:  uint64(0),
			High: 1,
		},
		SpanID:        model.SpanID(0),
		OperationName: "operation",
		Process: &model.Process{
			ServiceName: "service",
			Tags:        dummyKv,
		},
		StartTime: tid.Add(time.Duration(1 * time.Millisecond)),
		Duration:  time.Duration(1 * time.Millisecond),
		Tags:      dummyKv,
		Logs: []model.Log{
			{
				Timestamp: tid,
				Fields:    dummyKv,
			},
		},
	}

	return testSpan
}

func writeSearchSpan(t *testing.T, sw *SpanWriter, traceID uint64, spanID uint64, operation string, tags map[string]string, start time.Time) {
	t.Helper()
	span := model.Span{
		TraceID:       model.TraceID{High: 1, Low: traceID},
		SpanID:        model.SpanID(spanID),
		OperationName: operation,
		Process:       &model.Process{ServiceName: "service"},
		StartTime:     start,
		Duration:      time.Millisecond,
	}
	for k, v := range tags {
		span.Tags = append(span.Tags, model.String(k, v))
	}
	require.NoError(t, sw.WriteSpan(context.Background(), &span))
}

func corruptSpanEncoding(t *testing.T, store *badger.DB, span *model.Span) {
	t.Helper()
	key, _, err := createTraceKV(span, protoEncoding, model.TimeAsEpochMicroseconds(span.StartTime))
	require.NoError(t, err)
	require.NoError(t, store.Update(func(txn *badger.Txn) error {
		return txn.SetEntry(&badger.Entry{
			Key:       key,
			UserMeta:  0x04,
			ExpiresAt: uint64(time.Now().Add(time.Hour).Unix()),
		})
	}))
}

func TestFindTraceIDsMatchesEveryIndexSeekWithinWindow(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, true)

		start := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
		tag := map[string]string{"k": "v"}
		at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }

		// Trace 1 has the tag and the operation on different spans, and the tag twice.
		writeSearchSpan(t, sw, 1, 1, "other", tag, at(10))
		writeSearchSpan(t, sw, 1, 2, "wanted", nil, at(11))
		writeSearchSpan(t, sw, 1, 3, "other", tag, at(12))
		// Trace 2 has the tag twice and never the operation.
		writeSearchSpan(t, sw, 2, 1, "other", tag, at(20))
		writeSearchSpan(t, sw, 2, 2, "other", tag, at(21))
		// Trace 3 has the operation only on a span outside the window.
		writeSearchSpan(t, sw, 3, 1, "other", tag, at(30))
		writeSearchSpan(t, sw, 3, 2, "wanted", nil, at(-1000))
		// Trace 4 has both on the same span.
		writeSearchSpan(t, sw, 4, 1, "wanted", tag, at(40))

		query := &spanstore.TraceQueryParameters{
			ServiceName:   "service",
			OperationName: "wanted",
			Tags:          tag,
			StartTimeMin:  at(0),
			StartTimeMax:  at(100),
		}
		ids, err := rw.FindTraceIDs(context.Background(), query)
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{{High: 1, Low: 4}, {High: 1, Low: 1}}, ids)

		query.NumTraces = 1
		ids, err = rw.FindTraceIDs(context.Background(), query)
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{{High: 1, Low: 4}}, ids)
	})
}

func TestFindTraceIDsForgetsRejectedTracesBeyondBound(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, true)

		start := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
		tag := map[string]string{"k": "v"}
		// The oldest trace is the only match, so every newer trace is rejected first.
		writeSearchSpan(t, sw, 1, 1, "wanted", tag, start)
		for i := range maxRejectedTraceIDs + 10 {
			writeSearchSpan(t, sw, uint64(i+2), 1, "other", tag, start.Add(time.Duration(i+1)*time.Millisecond))
		}

		ids, err := rw.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
			ServiceName:   "service",
			OperationName: "wanted",
			Tags:          tag,
			StartTimeMin:  start.Add(-time.Second),
			StartTimeMax:  time.Now(),
		})
		require.NoError(t, err)
		assert.Equal(t, []model.TraceID{{High: 1, Low: 1}}, ids)
	})
}

func TestFindTraceIDsReturnsSpanDecodeErrors(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, true)

		testSpan := createDummySpan()
		require.NoError(t, sw.WriteSpan(context.Background(), &testSpan))
		corruptSpanEncoding(t, store, &testSpan)

		for name, serviceName := range map[string]string{"index seek": "service", "time range": ""} {
			t.Run(name, func(t *testing.T) {
				_, err := rw.FindTraceIDs(context.Background(), &spanstore.TraceQueryParameters{
					ServiceName:  serviceName,
					DurationMin:  time.Microsecond,
					StartTimeMin: testSpan.StartTime.Add(-time.Hour),
					StartTimeMax: testSpan.StartTime.Add(time.Hour),
				})
				require.EqualError(t, err, "unknown encoding type: 0x04")
			})
		}
	})
}

func TestScanTraces(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		cache := NewCacheStore(store, time.Hour)
		sw := NewSpanWriter(store, cache, time.Hour)
		rw := NewTraceReader(store, cache, false)

		start := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
		writeSearchSpan(t, sw, 1, 1, "op", nil, start.Add(-time.Hour))
		writeSearchSpan(t, sw, 1, 2, "op", nil, start)
		writeSearchSpan(t, sw, 1, 3, "op", nil, start.Add(time.Millisecond))
		writeSearchSpan(t, sw, 2, 1, "op", nil, start.Add(-time.Hour))

		var spanCounts []int
		err := rw.ScanTraces(start.Add(-time.Second), start.Add(time.Second), func(trace *model.Trace) error {
			spanCounts = append(spanCounts, len(trace.Spans))
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []int{3}, spanCounts)

		stop := errors.New("stop")
		err = rw.ScanTraces(start.Add(-time.Second), start.Add(time.Second), func(*model.Trace) error {
			return stop
		})
		require.ErrorIs(t, err, stop)

		corrupted := model.Span{TraceID: model.TraceID{High: 1, Low: 1}, SpanID: 2, StartTime: start}
		corruptSpanEncoding(t, store, &corrupted)
		err = rw.ScanTraces(start.Add(-time.Second), start.Add(time.Second), func(*model.Trace) error {
			return nil
		})
		require.EqualError(t, err, "unknown encoding type: 0x04")
	})
}

func TestOldestFirstPop(t *testing.T) {
	t.Parallel()
	h := &oldestFirst{}
	for _, startTime := range []uint64{3, 1, 2} {
		heap.Push(h, traceStart{startTime: startTime})
	}
	assert.Equal(t, uint64(1), heap.Pop(h).(traceStart).startTime)
	assert.Equal(t, 2, h.Len())
}

func TestOldReads(t *testing.T) {
	t.Parallel()
	runWithBadger(t, func(store *badger.DB, t *testing.T) {
		timeNow := model.TimeAsEpochMicroseconds(time.Now())
		s1Key := createIndexKey(serviceNameIndexKey, []byte("service1"), timeNow, model.TraceID{High: 0, Low: 0})
		s1o1Key := createIndexKey(operationNameIndexKey, []byte("service1operation1"), timeNow, model.TraceID{High: 0, Low: 0})

		tid := time.Now().Add(1 * time.Minute)

		writer := func() {
			store.Update(func(txn *badger.Txn) error {
				txn.SetEntry(&badger.Entry{
					Key:       s1Key,
					ExpiresAt: uint64(tid.Unix()),
				})
				txn.SetEntry(&badger.Entry{
					Key:       s1o1Key,
					ExpiresAt: uint64(tid.Unix()),
				})
				return nil
			})
		}

		cache := NewCacheStore(store, time.Duration(-1*time.Hour))
		writer()

		nuTid := tid.Add(1 * time.Hour)

		cache.Update("service1", "operation1", uint64(tid.Unix()))
		cache.services["service1"] = uint64(nuTid.Unix())
		cache.operations["service1"]["operation1"] = uint64(nuTid.Unix())

		// This is equivalent to populate caches of cache
		_ = NewTraceReader(store, cache, true)

		// Now make sure we didn't use the older timestamps from the DB
		assert.Equal(t, uint64(nuTid.Unix()), cache.services["service1"])
		assert.Equal(t, uint64(nuTid.Unix()), cache.operations["service1"]["operation1"])
	})
}
