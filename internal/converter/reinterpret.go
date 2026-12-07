// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package converter

// ReinterpretAsUint64 returns the uint64 that has the same bit pattern as v.
//
// Thrift and Cassandra have no unsigned 64-bit type, so they carry a uint64 of
// the Jaeger model (a trace or span ID, a hash, a timestamp) as the int64 with
// the same bits. This function reads such a value back. It is the inverse of
// ReinterpretAsInt64 and checks no range: a negative v yields 1<<63 or more.
func ReinterpretAsUint64(v int64) uint64 {
	return uint64(v) //nolint:gosec // G115: keeping the bit pattern is the purpose of this function
}

// ReinterpretAsInt64 returns the int64 that has the same bit pattern as v.
//
// It is the inverse of ReinterpretAsUint64, for writing a uint64 to a data
// model that has only signed integers. It checks no range: a v of 1<<63 or
// more yields a negative number.
func ReinterpretAsInt64(v uint64) int64 {
	return int64(v) //nolint:gosec // G115: keeping the bit pattern is the purpose of this function
}
