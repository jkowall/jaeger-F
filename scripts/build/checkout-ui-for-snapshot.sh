#!/bin/bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# checkout-ui-for-snapshot.sh
#
# Used by snapshot builds (push to main) to check out the jaeger-ui commit
# recorded in this repository's jaeger-ui gitlink into an ephemeral directory,
# then export JAEGER_UI_DIR so that subsequent `make build-ui` does a source
# build of that commit, with the short SHA appended to the UI version.
#
# The UI commit must be the gitlink: the snapshot publish job holds registry
# credentials, and `make build-ui` runs the UI tree's Makefile and package
# scripts. Never resolve a jaeger-ui branch here; a commit only reaches this
# build after a submodule bump has been reviewed in this repository.
#
# The commit is fetched by object ID from the local jaeger-ui submodule, so the
# submodule must be initialized (actions/checkout with `submodules: true`).
#
# In CI (GITHUB_ENV is set): writes the following to $GITHUB_ENV so they are
#   available to subsequent workflow steps:
#     JAEGER_UI_DIR              — path to the snapshot checkout
#     JAEGER_UI_SKIP_RELEASE_CHECK — tells rebuild-ui.sh to skip the tag lookup
# Locally (no GITHUB_ENV): eval the output to set the variables in the current shell:
#   eval "$(bash scripts/build/checkout-ui-for-snapshot.sh)"

set -euf -o pipefail

REPO_ROOT=$(git rev-parse --show-toplevel)
UI_SUBMODULE="${REPO_ROOT}/jaeger-ui"
WORK_DIR="${RUNNER_TEMP:-/tmp}/jaeger-ui-snapshot"

read -r UI_MODE UI_TYPE UI_SHA _ < <(git -C "${REPO_ROOT}" ls-tree HEAD jaeger-ui) || true
if [[ "${UI_MODE:-}" != "160000" || "${UI_TYPE:-}" != "commit" || ! "${UI_SHA:-}" =~ ^[0-9a-f]{40}([0-9a-f]{24})?$ ]]; then
    echo "jaeger-ui is not a submodule gitlink at HEAD" >&2
    exit 1
fi

echo "Using jaeger-ui commit recorded at HEAD: ${UI_SHA}" >&2

if ! git -C "${UI_SUBMODULE}" cat-file -e "${UI_SHA}^{commit}" 2>/dev/null; then
    echo "jaeger-ui commit ${UI_SHA} is not present in ${UI_SUBMODULE}; initialize the submodule first" >&2
    exit 1
fi

rm -rf "${WORK_DIR}"
mkdir -p "${WORK_DIR}"
git -C "${WORK_DIR}" init --quiet
git -C "${WORK_DIR}" fetch --quiet --depth=1 "file://${UI_SUBMODULE}" "${UI_SHA}"
git -C "${WORK_DIR}" checkout --quiet --detach "${UI_SHA}"

CHECKED_OUT_SHA=$(git -C "${WORK_DIR}" rev-parse --verify HEAD)
if [[ "${CHECKED_OUT_SHA}" != "${UI_SHA}" ]]; then
    echo "Snapshot checkout is at ${CHECKED_OUT_SHA}, expected ${UI_SHA}" >&2
    exit 1
fi

# Patch the version in package.json to include the short SHA, so the About panel
# shows e.g. "Jaeger UI v2.18.0-1c082b77" instead of "v2.18.0".  This only
# modifies the ephemeral WORK_DIR checkout; the submodule is untouched.
UI_SHORT_SHA="${UI_SHA:0:8}"
PKG="${WORK_DIR}/packages/jaeger-ui/package.json"
BASE_VERSION=$(python3 -c "import sys,json; print(json.load(open(sys.argv[1]))['version'])" "${PKG}")
python3 -c "
import sys, json
path = sys.argv[1]
short_sha = sys.argv[2]
d = json.load(open(path))
d['version'] = d['version'] + '-' + short_sha
open(path, 'w').write(json.dumps(d, indent=2) + '\n')
" "${PKG}" "${UI_SHORT_SHA}"
echo "Patched jaeger-ui version to ${BASE_VERSION}-${UI_SHORT_SHA}" >&2

# Export JAEGER_UI_DIR so subsequent `make build-ui` uses this checkout instead of
# the submodule. JAEGER_UI_SKIP_RELEASE_CHECK tells rebuild-ui.sh to skip the
# git fetch --unshallow + tag lookup and always do a source build.
# In CI (GITHUB_ENV set) the variables persist to following steps;
# locally, eval the output: eval "$(bash scripts/build/checkout-ui-for-snapshot.sh)"
if [[ -n "${GITHUB_ENV:-}" ]]; then
    echo "JAEGER_UI_DIR=${WORK_DIR}" >> "${GITHUB_ENV}"
    echo "JAEGER_UI_SKIP_RELEASE_CHECK=true" >> "${GITHUB_ENV}"
else
    echo "export JAEGER_UI_DIR='${WORK_DIR}'"
    echo "export JAEGER_UI_SKIP_RELEASE_CHECK=true"
fi
