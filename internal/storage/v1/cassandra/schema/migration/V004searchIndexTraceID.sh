#!/usr/bin/env bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# Recreate service_name_index and service_operation_index with trace_id in the
# clustering key, so that spans from different traces that share a service,
# operation and start time each keep their own index row instead of the last
# write replacing the trace_id of the earlier one.
#
# Cassandra cannot change the primary key of an existing table, so each table is
# exported to CSV, dropped, recreated with the new key and the same TTL, and the
# exported rows are imported back. Index writes made while a table is dropped
# fail, so stop the collectors or accept that those spans are missing from
# service and operation search.
#
# Sample usage: KEYSPACE=jaeger_v1 CQL_CMD='cqlsh host 9042 -u test_user -p test_password --request-timeout=3000' bash
# ./V004searchIndexTraceID.sh

set -euo pipefail

function usage {
    >&2 echo "Error: $1"
    >&2 echo ""
    >&2 echo "Usage: KEYSPACE={keyspace} CQL_CMD={cql_cmd} $0"
    >&2 echo ""
    >&2 echo "The following parameters can be set via environment:"
    >&2 echo "  KEYSPACE           - keyspace"
    >&2 echo "  CQL_CMD            - cqlsh host port -u user -p password"
    >&2 echo "  ASSUME_YES         - set to 'true' to skip the confirmation prompts"
    >&2 echo ""
    exit 1
}

confirm() {
    if [[ ${ASSUME_YES:-} == "true" ]]; then
        return
    fi
    read -r -p "${1:-Continue? [y/N]} " response
    case "$response" in
        [yY][eE][sS]|[yY])
            true
            ;;
        *)
            exit 1
            ;;
    esac
}

if [[ ${KEYSPACE:-} == "" ]]; then
   usage "missing KEYSPACE parameter"
fi

if [[ ${KEYSPACE} =~ [^a-zA-Z0-9_] ]]; then
    usage "invalid characters in KEYSPACE=$KEYSPACE parameter, please use letters, digits or underscores"
fi

keyspace=${KEYSPACE}
cqlsh_cmd=${CQL_CMD:-cqlsh}

echo "Using cql command: $cqlsh_cmd"

# cql_value prints the single value returned by a one-column, one-row query.
cql_value() {
    ${cqlsh_cmd} -e "$1" | awk 'header && NF { print; exit } /^ *-+ *$/ { header = 1 }' | tr -d ' '
}

# migrate_table <table> <partition key columns> <column names> <column definitions>
migrate_table() {
    local table=$1
    local partition_key=$2
    local columns=$3
    local column_definitions=$4
    local csv_file=${table}.csv

    local kind
    kind=$(cql_value "select kind from system_schema.columns WHERE keyspace_name='$keyspace' AND table_name='$table' AND column_name='trace_id';")
    if [[ ${kind} == "clustering" ]]; then
        echo "$keyspace.$table already has trace_id in its clustering key, skipping"
        return
    fi
    if [[ ${kind} != "regular" ]]; then
        echo "Could not find column trace_id in $keyspace.$table (kind: '$kind')"
        exit 1
    fi

    local ttl
    ttl=$(cql_value "select default_time_to_live from system_schema.tables WHERE keyspace_name='$keyspace' AND table_name='$table';")
    if [[ ! ${ttl} =~ ^[0-9]+$ ]]; then
        echo "Could not read default_time_to_live of $keyspace.$table (got '$ttl')"
        exit 1
    fi

    echo "About to export $keyspace.$table to $csv_file, drop it and recreate it with trace_id in the clustering key (ttl: $ttl)"
    confirm

    rm -f "${csv_file}"
    ${cqlsh_cmd} -e "COPY $keyspace.$table ($columns) TO '$csv_file';"
    if [[ ! -f ${csv_file} ]]; then
        echo "Could not find $csv_file. Export from cassandra was probably not successful"
        exit 1
    fi

    ${cqlsh_cmd} -e "DROP TABLE IF EXISTS $keyspace.$table;"

    ${cqlsh_cmd} -e "CREATE TABLE IF NOT EXISTS $keyspace.$table (
    $column_definitions,
    PRIMARY KEY (($partition_key), start_time, trace_id)
) WITH CLUSTERING ORDER BY (start_time DESC)
    AND compaction = {
        'compaction_window_size': '1',
        'compaction_window_unit': 'HOURS',
        'class': 'org.apache.cassandra.db.compaction.TimeWindowCompactionStrategy'
    }
    AND default_time_to_live = $ttl
    AND speculative_retry = 'NONE'
    AND gc_grace_seconds = 10800;"

    echo "Import data to new table: $keyspace.$table from $csv_file"
    ${cqlsh_cmd} -e "COPY $keyspace.$table ($columns) FROM '$csv_file';"
}

migrate_table service_operation_index \
    "service_name, operation_name" \
    "service_name, operation_name, start_time, trace_id" \
    "service_name text, operation_name text, start_time bigint, trace_id blob"
migrate_table service_name_index \
    "service_name, bucket" \
    "service_name, bucket, start_time, trace_id" \
    "service_name text, bucket int, start_time bigint, trace_id blob"

echo "service_name_index and service_operation_index now keep one row per trace for each start time"
