#!/bin/bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0
#
# shunit2 tests for es-credentials.sh.

SHUNIT2="${SHUNIT2:?'expecting SHUNIT2 env var pointing to a dir with https://github.com/kward/shunit2 clone'}"

credentials="$(cd "$(dirname "$0")" && pwd)/es-credentials.sh"

# Each case runs in a child shell, so that the variables it exports do not leak into the next.
run_setup() {
  # shellcheck disable=SC2016
  env -u ES_PASSWORD -u ES_USERNAME -u ES_CURL_CONFIG -u GITHUB_ACTIONS "$@" bash -c '
    set -euf -o pipefail
    source "$1"
    setup_es_credentials
    printf "%s\n%s\n" "${ES_USERNAME}" "${ES_PASSWORD}"
    cat "${ES_CURL_CONFIG}"
    cleanup_es_credentials
    [[ ! -e "${ES_CURL_CONFIG}" ]] && echo "removed"
  ' _ "$credentials"
}

testGeneratesAPasswordWhenUnset() {
  out=$(run_setup)
  assertEquals "exit 0" 0 $?
  username=$(sed -n 1p <<<"$out")
  password=$(sed -n 2p <<<"$out")
  assertEquals "elastic" "$username"
  assertEquals "48 hex characters" 48 "${#password}"
  assertContains "$out" "user = \"elastic:${password}\""
  assertContains "$out" "removed"
}

testGeneratesADifferentPasswordEachRun() {
  first=$(run_setup | sed -n 2p)
  second=$(run_setup | sed -n 2p)
  assertNotEquals "$first" "$second"
}

testKeepsASuppliedPassword() {
  out=$(run_setup ES_PASSWORD=placeholder-password)
  assertEquals "placeholder-password" "$(sed -n 2p <<<"$out")"
  assertContains "$out" 'user = "elastic:placeholder-password"'
}

testEscapesTheCurlConfigValue() {
  out=$(run_setup 'ES_PASSWORD=pla"ce\holder')
  assertContains "$out" 'user = "elastic:pla\"ce\\holder"'
}

testMasksThePasswordOnGitHubActions() {
  out=$(run_setup GITHUB_ACTIONS=true ES_PASSWORD=placeholder-password)
  assertContains "$out" "::add-mask::placeholder-password"
  out=$(run_setup ES_PASSWORD=placeholder-password)
  assertNotContains "$out" "::add-mask::"
}

testDoesNotTraceThePassword() {
  # shellcheck disable=SC2016
  out=$(env -u GITHUB_ACTIONS ES_PASSWORD=placeholder-password bash -c '
    set -euf -o pipefail
    source "$1"
    set -x
    setup_es_credentials
    [[ $- == *x* ]] && echo "xtrace restored"
    cleanup_es_credentials
  ' _ "$credentials" 2>&1)
  assertContains "$out" "xtrace restored"
  assertNotContains "$out" "placeholder-password"
}

# shellcheck disable=SC1091
source "${SHUNIT2}/shunit2"
