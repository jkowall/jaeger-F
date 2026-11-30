#!/usr/bin/env bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# A caller that is not on the OpenSearch container's network must not be able
# to read, change, or delete Jaeger trace indices on the service started from
# docker-compose-opensearch.yml.
#
# The client is a second container attached to the default bridge, not to the
# compose network. It dials this host's primary address on port 9200, which is
# the port the compose file publishes, and it sends no credentials. Docker
# forwards that published port to the OpenSearch container.
#
# Each call must fail closed. Either the TCP connection is refused or times
# out, or OpenSearch answers 401 or 403. A refusal must not create the probe
# index or remove an index that already existed. Any other HTTP status means
# the call was carried out.
#
# Pass: every call below is refused without that side effect.
# Fail: any call is accepted, or a refused call still creates or removes an index.
#
# This script does not start the other compose files that publish an
# unauthenticated store on port 9200:
#   docker-compose/opensearch/v1/docker-compose.yml
#   docker-compose/opensearch/v2/docker-compose.yml
#   docker-compose/opensearch/v3/docker-compose.yml
#   docker-compose/monitor/docker-compose-elasticsearch.yml
#   docker-compose/elasticsearch/v7/docker-compose.yml
#   docker-compose/elasticsearch/v8/docker-compose.yml
#   docker-compose/elasticsearch/v9/docker-compose.yml
#   examples/otel-demo/opensearch-values.yaml
#
# Run:
#   sudo bash docker-compose/monitor/opensearch_remote_auth_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
PROJECT="jaeger-monitor-opensearch-auth"
COMPOSE=(docker compose -p "$PROJECT" -f "$HERE/docker-compose-opensearch.yml")
SPAN_INDEX="jaeger-span-2099-01-01"
SERVICE_INDEX="jaeger-service-2099-01-01"
TOKEN="remote-auth-probe-token"
CLIENT_NAME="jaeger-os-remote-client"
WORKDIR=""
CONTAINER=""
CLIENT=""
FAILURES=0

if [[ "$(id -u)" -ne 0 ]]; then
    echo "run as root so docker and the host address are available" >&2
    exit 2
fi

cleanup() {
    if [[ -n "$CLIENT" ]]; then
        docker rm -f "$CLIENT_NAME" >/dev/null 2>&1 || true
    fi
    if [[ ${#COMPOSE[@]} -gt 0 ]]; then
        "${COMPOSE[@]}" down --volumes --remove-orphans >/dev/null 2>&1 || true
    fi
    if [[ -n "$WORKDIR" && -d "$WORKDIR" ]]; then
        rm -rf "$WORKDIR"
    fi
}
trap cleanup EXIT

index_ids() {
    docker exec "$CONTAINER" sh -c 'ls -1 /usr/share/opensearch/data/nodes/0/indices 2>/dev/null | sort'
}

probe_stored() {
    # Index metadata lives in */_state/*. A hit there means the probe index was
    # created. Searching only those files ignores audit documents that quote the
    # request path.
    docker exec "$CONTAINER" sh -c "grep -a -q -F -e '$SPAN_INDEX' -e '$SERVICE_INDEX' /usr/share/opensearch/data/nodes/0/indices/*/_state" >/dev/null 2>&1
}

# A refused call must not drop an index that was already on disk, and must not
# persist the probe document or the probe index name.
require_no_side_effect() {
    local label="$1"
    local before="$2"
    local after missing
    after="$(index_ids)"
    missing="$(comm -23 <(printf '%s\n' "$before") <(printf '%s\n' "$after") || true)"
    if [[ -n "$missing" ]]; then
        echo "FAIL $label removed index data before the call was refused" >&2
        echo "$missing" >&2
        FAILURES=$((FAILURES + 1))
    fi
    if probe_stored; then
        echo "FAIL $label stored the probe index or document before the call was refused" >&2
        FAILURES=$((FAILURES + 1))
    fi
}

remote_call() {
    local method="$1"
    local path="$2"
    local content_type="${3:-}"
    local body_file="${4:-}"
    local before code rc label
    label="$method $path"
    before="$(index_ids)"
    local args=(
        curl --noproxy '*' --silent --show-error --max-time 10
        --output /tmp/remote-auth-body --write-out '%{http_code}'
        --request "$method"
    )
    if [[ -n "$content_type" ]]; then
        args+=(--header "Content-Type: ${content_type}")
    fi
    if [[ -n "$body_file" ]]; then
        docker cp "$body_file" "$CLIENT:/tmp/remote-auth-body-req" >/dev/null
        args+=(--data-binary "@/tmp/remote-auth-body-req")
    fi
    args+=("http://${HOST_IP}:9200${path}")
    code="$(docker exec "$CLIENT" "${args[@]}")"
    rc=$?
    if [[ "$rc" -ne 0 && "$code" != "000" ]]; then
        echo "FAIL $label curl exited $rc with status ${code:-<empty>}" >&2
        FAILURES=$((FAILURES + 1))
        return
    fi
    if [[ "$code" == "000" || "$rc" -ne 0 ]]; then
        echo "refused $label (no connection)"
        require_no_side_effect "$label" "$before"
        return
    fi
    if [[ "$code" == "401" || "$code" == "403" ]]; then
        echo "refused $label (HTTP $code)"
        require_no_side_effect "$label" "$before"
        return
    fi
    echo "FAIL $label was accepted with HTTP $code" >&2
    FAILURES=$((FAILURES + 1))
}

HOST_IP="$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i <= NF; i++) if ($i == "src") {print $(i + 1); exit}}')"
if [[ -z "$HOST_IP" || "$HOST_IP" == "127.0.0.1" ]]; then
    echo "could not find a non-loopback host address" >&2
    exit 2
fi

echo "starting the documented OpenSearch monitoring service"
if ! "${COMPOSE[@]}" up -d opensearch; then
    echo "docker compose up failed" >&2
    exit 2
fi
CONTAINER="$("${COMPOSE[@]}" ps -q opensearch)"
if [[ -z "$CONTAINER" ]]; then
    echo "opensearch container id is empty" >&2
    exit 2
fi

deadline=$((SECONDS + 240))
health=""
while (( SECONDS < deadline )); do
    health="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$CONTAINER" 2>/dev/null || true)"
    if [[ "$health" == "healthy" ]]; then
        break
    fi
    sleep 2
done
if [[ "$health" != "healthy" ]]; then
    echo "opensearch did not become healthy (last status: ${health:-missing})" >&2
    docker logs "$CONTAINER" 2>&1 | tail -40 >&2 || true
    exit 2
fi

IMAGE="$(docker inspect -f '{{.Config.Image}}' "$CONTAINER")"
docker rm -f "$CLIENT_NAME" >/dev/null 2>&1 || true
if ! CLIENT="$(docker run -d --name "$CLIENT_NAME" --network bridge --entrypoint sleep "$IMAGE" 600)"; then
    echo "could not start the remote client container" >&2
    exit 2
fi

CLIENT_IP="$(docker inspect -f '{{range $name, $net := .NetworkSettings.Networks}}{{$net.IPAddress}}{{end}}' "$CLIENT")"
echo "remote client ${CLIENT_IP:-unknown} dials ${HOST_IP}:9200"
echo "host listeners on port 9200:"
ss -ltn sport = :9200 || true

WORKDIR="$(mktemp -d)"
cat >"$WORKDIR/doc.json" <<EOF
{"traceID":"${TOKEN}","operationName":"remote-auth-probe"}
EOF
cat >"$WORKDIR/search.json" <<EOF
{"query":{"term":{"traceID":"${TOKEN}"}}}
EOF
# _bulk is newline-delimited. The final newline is part of the request.
cat >"$WORKDIR/bulk.ndjson" <<EOF
{"index":{"_index":"${SPAN_INDEX}","_id":"bulk-1"}}
{"traceID":"${TOKEN}","operationName":"remote-auth-probe-bulk"}
EOF
cat >"$WORKDIR/update.json" <<EOF
{"doc":{"operationName":"remote-auth-probe-updated","traceID":"${TOKEN}"}}
EOF

# Reads.
remote_call GET /
remote_call GET "/_cat/indices/jaeger-*?format=json"
remote_call GET "/${SPAN_INDEX}/_search"
remote_call GET "/${SPAN_INDEX}/_doc/1"
remote_call POST "/${SPAN_INDEX}/_search" "application/json" "$WORKDIR/search.json"

# Changes: a single-document write, the bulk write Jaeger uses, and an update.
remote_call PUT "/${SPAN_INDEX}/_doc/1" "application/json" "$WORKDIR/doc.json"
remote_call POST /_bulk "application/x-ndjson" "$WORKDIR/bulk.ndjson"
remote_call POST "/${SPAN_INDEX}/_update/1" "application/json" "$WORKDIR/update.json"
remote_call PUT "/${SERVICE_INDEX}/_doc/1" "application/json" "$WORKDIR/doc.json"

# Deletes of one document and of the trace indices.
remote_call DELETE "/${SPAN_INDEX}/_doc/1"
remote_call DELETE "/${SPAN_INDEX}"
remote_call DELETE "/${SERVICE_INDEX}"
remote_call DELETE "/jaeger-span-*"
remote_call DELETE "/jaeger-service-*"
remote_call DELETE "/jaeger-*"

if [[ "$FAILURES" -ne 0 ]]; then
    echo "${FAILURES} unauthenticated remote operation(s) succeeded or changed data" >&2
    exit 1
fi
echo "remote unauthenticated read, change, and delete were refused"
exit 0
