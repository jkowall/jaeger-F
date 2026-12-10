#!/bin/bash

# Copyright (c) 2024 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

set -euxf -o pipefail

# JAEGER_UI_DIR can be overridden to use a local checkout instead of the submodule:
#   JAEGER_UI_DIR=/path/to/jaeger-ui make rebuild-ui
JAEGER_UI_DIR="${JAEGER_UI_DIR:-jaeger-ui}"

cd "${JAEGER_UI_DIR}"

# Always build from the checked-out source. Release assets published on GitHub
# are not bound to the submodule commit, so they cannot be trusted as a
# substitute for it; dependencies are pinned by the committed pnpm-lock.yaml.

# nvm is only available in local environments; CI uses actions/setup-node instead.
if type nvm &>/dev/null 2>&1; then nvm use; fi
# jaeger-ui is pnpm-based (pinned via its package.json "packageManager" field).
# In CI the setup-node.js action installs pnpm; locally, enable it via corepack.
if ! type pnpm &>/dev/null 2>&1; then corepack enable; fi
# Delegate install+build to jaeger-ui's own Makefile so the build recipe stays
# owned by the UI repo (make reinstall = pnpm install --frozen-lockfile).
make reinstall && make build
