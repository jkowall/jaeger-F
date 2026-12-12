#!/bin/bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# Sourced by the e2e scripts that start docker-compose/elasticsearch/*/docker-compose.yml or
# docker-compose/monitor/docker-compose-elasticsearch.yml. Those stacks require a password for the
# built-in elastic user and have no default.

# setup_es_credentials exports ES_USERNAME and ES_PASSWORD, which the compose files, the
# integration tests, es-rollover, es-index-cleaner and Jaeger read. It generates a password for
# this run unless ES_PASSWORD is already set, and writes the credentials to a curl config file
# named by ES_CURL_CONFIG, so that a curl call traced by set -x does not print the password.
setup_es_credentials() {
  local xtrace=""
  if [[ $- == *x* ]]; then
    xtrace="on"
    set +x
  fi
  export ES_USERNAME=elastic
  if [[ -z "${ES_PASSWORD:-}" ]]; then
    ES_PASSWORD="$(openssl rand -hex 24)"
  fi
  export ES_PASSWORD
  if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
    echo "::add-mask::${ES_PASSWORD}"
  fi
  local escaped="${ES_PASSWORD//\\/\\\\}"
  escaped="${escaped//\"/\\\"}"
  ES_CURL_CONFIG="$(mktemp)"
  printf 'user = "%s:%s"\n' "${ES_USERNAME}" "${escaped}" > "${ES_CURL_CONFIG}"
  export ES_CURL_CONFIG
  if [[ -n "${xtrace}" ]]; then
    set -x
  fi
}

cleanup_es_credentials() {
  if [[ -n "${ES_CURL_CONFIG:-}" ]]; then
    rm -f "${ES_CURL_CONFIG}"
  fi
}
