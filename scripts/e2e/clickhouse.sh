#!/bin/bash

# Copyright (c) 2025 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

set -euxf -o pipefail

success="false"
timeout=600
end_time=$((SECONDS + timeout))
container_name="clickhouse"

setup_clickhouse() {
    echo "Starting ClickHouse with $compose_file"
    # The compose file commits no password, so each run gets its own. Tracing is off while it is
    # set, so that the value stays out of the log.
    set +x
    if [[ -z "${CLICKHOUSE_PASSWORD:-}" ]]; then
        CLICKHOUSE_PASSWORD="$(openssl rand -hex 24)"
    fi
    export CLICKHOUSE_PASSWORD
    set -x
    bash scripts/utils/retry.sh docker compose -f "$compose_file" pull
    docker compose -f "$compose_file" up -d
}

# The compose file publishes no port on the host, so the tests connect to the container's address
# on its compose network, which the host can route to.
export_clickhouse_address() {
    local ip
    ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${container_name}")
    if [[ -z "${ip}" ]]; then
        echo "❌ ERROR: could not determine the address of $container_name"
        exit 1
    fi
    export CLICKHOUSE_ADDRESS="${ip}:9000"
}

healthcheck_clickhouse() {
    local wait_seconds=10

    while [ $SECONDS -lt $end_time ]; do
        status=$(docker inspect -f '{{ .State.Health.Status }}' "${container_name}")
        if [[ ${status} == "healthy" ]]; then
            echo "✅ $container_name is healthy"
            return 0
        fi
        echo "Waiting for $container_name to be healthy. Current status: $status"
        sleep $wait_seconds
    done

    echo "❌ ERROR: $container_name did not become healthy in time"
    exit 1
}

dump_logs() {
    echo "::group::🚧 🚧 🚧 Clickhouse logs"
    docker compose -f "${compose_file}" logs
    echo "::endgroup::"
}

teardown_clickhouse() {
    if [[ "$success" == "false" ]]; then
        dump_logs "${compose_file}"
    fi
    docker compose -f "$compose_file" down
}

run_integration_test() {
    local storage_test=$1
    local clickhouse_version=$2
    compose_file="docker-compose/clickhouse/docker-compose-${clickhouse_version}.yml"
    if [ ! -f "$compose_file" ]; then
        echo "ERROR: Compose file not found: $compose_file"
        exit 1
    fi
    setup_clickhouse
    trap teardown_clickhouse EXIT
    healthcheck_clickhouse
    export_clickhouse_address
    if [[ "${storage_test}" == "e2e" ]]; then
        STORAGE=clickhouse make jaeger-v2-storage-integration-test
    elif [[ "${storage_test}" == "compat" ]]; then
        STORAGE=clickhouse make jaeger-v2-backward-compatibility-test
    elif [[ "${storage_test}" == "direct" ]]; then
        STORAGE=clickhouse make storage-integration-test
    else
        echo "ERROR: Invalid argument value storage_test=${storage_test}, expecting direct, e2e or compat"
        exit 1
    fi
    success="true"
}

main() {
    if [ $# -ne 2 ]; then
        echo "Usage: $0 <e2e|direct|compat> <lts-march|lts-august>"
        exit 1
    fi
    local storage_test=$1
    local clickhouse_version=$2
    echo "Executing ClickHouse ${storage_test} integration tests (${clickhouse_version})"
    run_integration_test "${storage_test}" "${clickhouse_version}"
}

main "$@"
