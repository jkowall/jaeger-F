// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import "os"

// The ClickHouse compose files publish no port and commit no password, so scripts/e2e/clickhouse.sh
// generates a password for each run and passes it, with the server's container address, to the
// suites and to the Jaeger binaries they start through these variables, which
// cmd/jaeger/config-clickhouse.yaml reads as well.
const (
	ClickHouseAddressEnvVar  = "CLICKHOUSE_ADDRESS"
	ClickHousePasswordEnvVar = "CLICKHOUSE_PASSWORD"
)

const clickHouseDefaultAddress = "127.0.0.1:9000"

// ClickHouseUsername is the user the compose files configure.
const ClickHouseUsername = "default"

// ClickHouseAddress returns the native-protocol address of the ClickHouse server under test.
func ClickHouseAddress() string {
	if address := os.Getenv(ClickHouseAddressEnvVar); address != "" {
		return address
	}
	return clickHouseDefaultAddress
}

// ClickHousePassword returns the password of ClickHouseUsername on the server under test.
func ClickHousePassword() string {
	return os.Getenv(ClickHousePasswordEnvVar)
}
