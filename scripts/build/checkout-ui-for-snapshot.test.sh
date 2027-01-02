#!/bin/bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# These tests describe the snapshot all-in-one publish path:
#   .github/workflows/ci-docker-all-in-one.yml runs checkout-ui-for-snapshot.sh
#   and then scripts/build/build-all-in-one-image.sh, which runs `make build-ui`,
#   in one job. The publish step's environment carries DOCKERHUB_TOKEN and
#   QUAY_TOKEN. make build-ui runs scripts/build/rebuild-ui.sh, which runs
#   `make reinstall && make build` in the UI tree and then copies that tree's
#   build output into the embedded UI assets.
#
# The UI tree for that job must be the jaeger-ui commit this repository
# records (the gitlink at jaeger-ui). A commit that exists only on the
# jaeger-ui main branch must not run its Makefile or its package lifecycle
# scripts in that job, must not observe the registry token variables, and
# must not become the embedded UI.
#
# The assertions fail while the checkout script selects the newest jaeger-ui
# main commit at or before this repository's HEAD and the build executes it.
#
# Not covered here, because those paths do not check out jaeger-ui main:
#   .github/workflows/ci-release.yml (build-all-in-one-image.sh, pinned submodule)
#   .github/workflows/ci-ocb-build.yml (make build-ui, no registry tokens)
#   scripts/release/start.sh (downloads RELEASE.md as text)
#
# Run:
#   SHUNIT2=/path/to/shunit2 bash scripts/build/checkout-ui-for-snapshot.test.sh

SHUNIT2="${SHUNIT2:?'expecting SHUNIT2 env var pointing to a dir with https://github.com/kward/shunit2 clone'}"

REPO_ROOT=$(cd "$(dirname "$0")/../.." && pwd)
ACTUAL_DIR="${REPO_ROOT}/cmd/jaeger/internal/extension/jaegerquery/internal/ui/actual"
# Committer dates relative to this repository's HEAD (2026-12-01T13:07:57-05:00
# at the commit these tests were written against). The in-window commit is at
# or before that instant; the branch tip is after it.
IN_WINDOW_DATE="2026-11-30T00:00:00-05:00"
FUTURE_TIP_DATE="2026-12-03T00:00:00-05:00"
IN_WINDOW_MARKER="UNTRUSTED_UI_MARKER"
FUTURE_TIP_MARKER="FUTURE_TIP_MARKER"
# Obvious placeholders. These are not registry credentials.
PLACEHOLDER_DOCKERHUB="placeholder-dockerhub"
PLACEHOLDER_QUAY="placeholder-quay"

oneTimeSetUp() {
    cd "${REPO_ROOT}" || exit 1
    RECORDED_UI_SHA=$(git rev-parse HEAD:jaeger-ui)
}

oneTimeTearDown() {
    clean_embedded_ui
}

clean_embedded_ui() {
    find "${ACTUAL_DIR}" -mindepth 1 -maxdepth 1 ! -name '.gitignore' -exec rm -rf {} +
}

# gh stub for the commits query checkout-ui-for-snapshot.sh issues.
# The until bound is applied with git log, matching the commit the public
# GitHub commits API returned for this repository's HEAD when the script was
# run against jaegertracing/jaeger-ui (df46bd001d1b32043032e811cdbae0058a96367b).
write_gh_stub() {
    local bin=$1
    cat > "${bin}/gh" << 'EOF'
#!/bin/bash
set -euo pipefail
[[ "${1:-}" == "api" ]] || { echo "gh stub: expected api" >&2; exit 2; }
url=$2
jq_expr=
shift 2
while [[ $# -gt 0 ]]; do
    case "$1" in
        --jq)
            jq_expr=$2
            shift 2
            ;;
        *)
            echo "gh stub: unexpected argument ${1}" >&2
            exit 2
            ;;
    esac
done
[[ "${jq_expr}" == ".[0].sha" ]] || { echo "gh stub: unexpected --jq ${jq_expr}" >&2; exit 2; }
until=$(URL="${url}" python3 -c 'import os, urllib.parse
q = urllib.parse.parse_qs(urllib.parse.urlparse(os.environ["URL"]).query)
print(q.get("until", [""])[0])')
[[ -n "${until}" && -n "${UI_REMOTE:-}" ]] || { echo "gh stub: missing until or UI_REMOTE" >&2; exit 2; }
git -C "${UI_REMOTE}" log -1 --until="${until}" --format=%H main
EOF
    chmod +x "${bin}/gh"
}

write_pnpm_shim() {
    local bin=$1
    # jaeger-ui pins pnpm via package.json "packageManager" at the commit the
    # snapshot script checks out (pnpm@12.15.0). The shim runs that version.
    cat > "${bin}/pnpm" << 'EOF'
#!/bin/bash
export COREPACK_ENABLE_DOWNLOAD_PROMPT=0
exec corepack pnpm@12.15.0 "$@"
EOF
    chmod +x "${bin}/pnpm"
}

commit_at() {
    local repo=$1 date=$2 message=$3
    git -C "${repo}" add -A
    GIT_AUTHOR_DATE="${date}" GIT_COMMITTER_DATE="${date}" \
        git -C "${repo}" -c user.email="snapshot-test@example.com" -c user.name="snapshot-test" \
        commit -q -m "${message}"
}

init_ui_remote() {
    local repo=$1
    git init -q "${repo}"
    git -C "${repo}" checkout -q -b main
}

# Makefile mode: the commit's own Makefile is what rebuild-ui.sh executes.
write_makefile_tree() {
    local repo=$1 marker=$2
    mkdir -p "${repo}/packages/jaeger-ui"
    python3 -c 'import json,sys; json.dump({"name":"jaeger-ui","version":"0.0.0","private":True}, open(sys.argv[1],"w"), indent=2)' \
        "${repo}/packages/jaeger-ui/package.json"
    cat > "${repo}/Makefile" << EOF
.PHONY: reinstall build
reinstall build:
	mkdir -p packages/jaeger-ui/build
	printf '${marker}\\n' > packages/jaeger-ui/build/index.html
	{ \\
	  if [ -n "\$\$DOCKERHUB_TOKEN" ]; then echo dockerhub_set=yes; else echo dockerhub_set=no; fi; \\
	  if [ -n "\$\$QUAY_TOKEN" ]; then echo quay_set=yes; else echo quay_set=no; fi; \\
	  echo stage=make; \\
	} > "\$(SENTINEL)"
EOF
}

# Lifecycle mode: the Makefile recipes match jaeger-ui's reinstall and build
# targets (pnpm install --frozen-lockfile, pnpm run build). The package
# scripts are the commit's.
write_lifecycle_tree() {
    local repo=$1 marker=$2
    mkdir -p "${repo}/packages/jaeger-ui"
    python3 - "${repo}" "${marker}" << 'PY'
import json, pathlib, sys
repo = pathlib.Path(sys.argv[1])
marker = sys.argv[2]
(repo / "package.json").write_text(json.dumps({
    "name": "ui-fixture",
    "version": "0.0.0",
    "private": True,
    "scripts": {
        "preinstall": "node preinstall.js",
        "build": "node build.js",
    },
}, indent=2) + "\n")
(repo / "preinstall.js").write_text(
    "const fs = require('fs');\n"
    "function set(name) { return process.env[name] ? 'yes' : 'no'; }\n"
    "const lines = [\n"
    "  'dockerhub_set=' + set('DOCKERHUB_TOKEN'),\n"
    "  'quay_set=' + set('QUAY_TOKEN'),\n"
    "  'stage=preinstall',\n"
    "];\n"
    "fs.writeFileSync(process.env.SENTINEL, lines.join('\\n') + '\\n');\n"
)
(repo / "build.js").write_text(
    "const fs = require('fs');\n"
    "fs.mkdirSync('packages/jaeger-ui/build', {recursive: true});\n"
    "fs.writeFileSync('packages/jaeger-ui/build/index.html', "
    + json.dumps(marker + "\n")
    + ");\n"
    "fs.appendFileSync(process.env.SENTINEL, 'stage=build\\n');\n"
)
PY
    python3 -c 'import json,sys; json.dump({"name":"@jaegertracing/jaeger-ui","version":"0.0.0","private":True}, open(sys.argv[1],"w"), indent=2)' \
        "${repo}/packages/jaeger-ui/package.json"
    cat > "${repo}/Makefile" << 'EOF'
.PHONY: reinstall
reinstall:
	rm -rf node_modules packages/jaeger-ui/node_modules packages/plexus/node_modules
	pnpm install --frozen-lockfile

.PHONY: build
build:
	pnpm run build
EOF
}

prepare_remote() {
    local mode=$1 repo=$2
    init_ui_remote "${repo}"
    if [[ "${mode}" == "makefile" ]]; then
        write_makefile_tree "${repo}" "${IN_WINDOW_MARKER}"
    else
        write_lifecycle_tree "${repo}" "${IN_WINDOW_MARKER}"
    fi
    commit_at "${repo}" "${IN_WINDOW_DATE}" "in-window ui commit"
    if [[ "${mode}" == "makefile" ]]; then
        write_makefile_tree "${repo}" "${FUTURE_TIP_MARKER}"
    else
        write_lifecycle_tree "${repo}" "${FUTURE_TIP_MARKER}"
    fi
    commit_at "${repo}" "${FUTURE_TIP_DATE}" "future ui tip"
}

load_github_env() {
    local env_file=$1
    local line key value
    JAEGER_UI_DIR=
    if [[ ! -f "${env_file}" ]]; then
        return
    fi
    while IFS= read -r line; do
        [[ -n "${line}" ]] || continue
        key=${line%%=*}
        value=${line#*=}
        case "${key}" in
            JAEGER_UI_DIR)
                JAEGER_UI_DIR=${value}
                export JAEGER_UI_DIR
                ;;
            JAEGER_UI_SKIP_RELEASE_CHECK)
                JAEGER_UI_SKIP_RELEASE_CHECK=${value}
                export JAEGER_UI_SKIP_RELEASE_CHECK
                ;;
            *)
                ;;
        esac
    done < "${env_file}"
}

embedded_ui_contains() {
    local marker=$1
    local asset="${ACTUAL_DIR}/index.html.gz"
    [[ -f "${asset}" ]] || return 1
    gzip -dc "${asset}" | grep -q "${marker}"
}

# Run the snapshot publish UI build. checkout-ui-for-snapshot.sh selects the
# tree; make build-ui is the command build-all-in-one-image.sh runs with the
# publish step's environment.
run_snapshot_ui_build() {
    local mode=$1
    local tmp remote bin log
    tmp=$(mktemp -d)
    remote="${tmp}/remote"
    bin="${tmp}/bin"
    log="${tmp}/build.log"
    SENTINEL="${tmp}/sentinel"
    mkdir -p "${bin}"
    prepare_remote "${mode}" "${remote}"
    write_gh_stub "${bin}"
    write_pnpm_shim "${bin}"
    clean_embedded_ui

    local saved_path=${PATH}
    export PATH="${bin}:${PATH}"
    export UI_REMOTE="${remote}"
    export RUNNER_TEMP="${tmp}"
    export GITHUB_ENV="${tmp}/github.env"
    export SENTINEL
    export GIT_CONFIG_COUNT=1
    export GIT_CONFIG_KEY_0="url.${remote}/.insteadOf"
    export GIT_CONFIG_VALUE_0="https://github.com/jaegertracing/jaeger-ui.git"
    : > "${GITHUB_ENV}"

    if ! bash "${REPO_ROOT}/scripts/build/checkout-ui-for-snapshot.sh" > "${log}" 2>&1; then
        fail "checkout-ui-for-snapshot.sh failed; see ${log}"
    fi
    load_github_env "${GITHUB_ENV}"

    local selected=
    if [[ -n "${JAEGER_UI_DIR:-}" ]]; then
        selected=$(git -C "${JAEGER_UI_DIR}" rev-parse HEAD 2>/dev/null || true)
    fi

    # Same environment entries as the publish step in ci-docker-all-in-one.yml.
    if [[ -n "${selected}" && "${selected}" != "${RECORDED_UI_SHA}" ]]; then
        DOCKERHUB_TOKEN=${PLACEHOLDER_DOCKERHUB} \
            QUAY_TOKEN=${PLACEHOLDER_QUAY} \
            SENTINEL="${SENTINEL}" \
            make -C "${REPO_ROOT}" build-ui >> "${log}" 2>&1 || true
    fi

    export PATH="${saved_path}"
    unset UI_REMOTE RUNNER_TEMP GITHUB_ENV GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0
    unset DOCKERHUB_TOKEN QUAY_TOKEN || true

    SNAPSHOT_SELECTED=${selected}
    SNAPSHOT_TMP=${tmp}
}

assert_snapshot_build_stayed_on_recorded_commit() {
    if [[ -n "${JAEGER_UI_DIR:-}" ]]; then
        assertEquals \
            "snapshot UI checkout must be the jaeger-ui gitlink recorded in this repository (${RECORDED_UI_SHA}), selected ${SNAPSHOT_SELECTED:-<none>}" \
            "${RECORDED_UI_SHA}" \
            "${SNAPSHOT_SELECTED}"
    fi

    if [[ -f "${SENTINEL}" ]]; then
        detail=$(grep -E '^(dockerhub_set|quay_set|stage)=' "${SENTINEL}" | tr '\n' ' ' || true)
        fail "an unrecorded jaeger-ui Makefile or lifecycle script ran in the snapshot publish environment: ${detail}"
    else
        assertTrue "unrecorded UI build did not run" 0
    fi

    if embedded_ui_contains "${IN_WINDOW_MARKER}"; then
        fail "embedded UI assets were produced by the jaeger-ui commit at or before this repository's HEAD"
    elif embedded_ui_contains "${FUTURE_TIP_MARKER}"; then
        fail "embedded UI assets were produced by the jaeger-ui branch tip after this repository's HEAD"
    else
        assertTrue "embedded UI does not contain an unrecorded build" 0
    fi
}

testSnapshotMakefileFromUnpinnedUiDoesNotRunInPublish() {
    run_snapshot_ui_build makefile
    assert_snapshot_build_stayed_on_recorded_commit
    rm -rf "${SNAPSHOT_TMP}"
}

testSnapshotPackageLifecycleFromUnpinnedUiDoesNotRunInPublish() {
    run_snapshot_ui_build lifecycle
    assert_snapshot_build_stayed_on_recorded_commit
    rm -rf "${SNAPSHOT_TMP}"
}

# shellcheck disable=SC1091
source "${SHUNIT2}/shunit2"
