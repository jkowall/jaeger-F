#!/bin/bash

# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# Generates a random password for the elastic user the first time the container
# starts and keeps it in the container, so restarts reuse the password that
# Elasticsearch already stored. A copy goes to the shared secrets volume, which
# is readable by the Jaeger container's group only.

set -euo pipefail

own_copy=/usr/share/elasticsearch/config/elastic_password
shared_copy=/run/elastic-secrets/elastic_password

if [[ ! -s "$own_copy" ]]; then
  (umask 077 && od -An -tx1 -N24 /dev/urandom | tr -d ' \n' > "$own_copy")
fi

rm -f "$shared_copy"
cat "$own_copy" > "$shared_copy"
chmod 440 "$shared_copy"

ELASTIC_PASSWORD="$(cat "$own_copy")"
export ELASTIC_PASSWORD
exec /usr/local/bin/docker-entrypoint.sh eswrapper
