#!/usr/bin/env bash
# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

# Fails while internal/storage/v1/cassandra/schema/docker.sh copies
# CASSANDRA_PASSWORD onto the cqlsh argv. Passes when every cqlsh process
# the installer starts receives that password through a channel another
# local user cannot read, and Cassandra 5.0.9 cqlsh would actually use it.
#
# The stand-in resolver follows apache/cassandra cassandra-5.0.9
# pylib/cqlshlib/cqlshmain.py (CONFIG_FILE at lines 198-208, read_options
# at lines 2059-2159) and pylib/cqlshlib/util.py is_file_secure (lines 117-132).
# The image that runs this entrypoint is cassandra:5.0.9
# (internal/storage/v1/cassandra/Dockerfile).

# shellcheck disable=SC1091
SHUNIT2="${SHUNIT2:?'expecting SHUNIT2 env var pointing to a dir with https://github.com/kward/shunit2 clone'}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DOCKER_SH="${SCRIPT_DIR}/docker.sh"

# Obvious placeholders. Not credentials.
PLACEHOLDER_USER="placeholder-cassandra-user"
PLACEHOLDER_PASSWORD="placeholder-cassandra-secret"

oneTimeSetUp() {
    RESOLVER="$(mktemp)"
    cat > "${RESOLVER}" << 'PY'
#!/usr/bin/env python3
"""Password resolution stand-in for Cassandra 5.0.9 cqlsh.

Transcribed from apache/cassandra tag cassandra-5.0.9:
  pylib/cqlshlib/cqlshmain.py lines 127-128, 137-138, 198-208, 2024-2028, 2059-2159
  pylib/cqlshlib/util.py lines 117-132
"""
import argparse
import configparser
import errno
import os
import stat
import sys


def is_file_secure(filename):
    try:
        st = os.stat(filename)
        uid = os.getuid()
    except OSError as e:
        if e.errno != errno.ENOENT:
            raise
        return True
    except AttributeError:
        return True
    return (uid == 0 or st.st_uid == uid) and stat.S_IMODE(st.st_mode) & (stat.S_IRGRP | stat.S_IROTH) == 0


def option_with_default(cparser_getter, section, option, default=None):
    try:
        return cparser_getter(section, option)
    except configparser.Error:
        return default


def resolve(argv):
    parser = argparse.ArgumentParser(add_help=False, allow_abbrev=False)
    parser.add_argument("-u", "--username")
    parser.add_argument("-p", "--password")
    parser.add_argument("--cqlshrc")
    parser.add_argument("--credentials")
    cf, _ = parser.parse_known_args(argv)

    default_cqlshrc = os.path.expanduser(os.path.join("~", ".cassandra", "cqlshrc"))
    if cf.cqlshrc is not None:
        config_file = os.path.expanduser(cf.cqlshrc)
        if not os.path.exists(config_file):
            config_file = default_cqlshrc
    else:
        config_file = default_cqlshrc
    cql_dir = os.path.dirname(config_file)

    configs = configparser.ConfigParser()
    configs.read(config_file)
    rawconfigs = configparser.RawConfigParser()
    rawconfigs.read(config_file)

    username_from_cqlshrc = option_with_default(configs.get, "authentication", "username")
    password_from_cqlshrc = option_with_default(rawconfigs.get, "authentication", "password")

    credentials_path = os.path.expanduser(option_with_default(
        configs.get, "authentication", "credentials", os.path.join(cql_dir, "credentials")))
    if cf.credentials is not None:
        credentials_path = os.path.expanduser(cf.credentials)
    if credentials_path is not None and not is_file_secure(credentials_path):
        credentials_path = ""

    username = cf.username
    password = cf.password
    if not username:
        credentials = configparser.ConfigParser()
        if credentials_path is not None:
            credentials.read(credentials_path)
        username = option_with_default(credentials.get, "plain_text_auth", "username", username_from_cqlshrc)
    if not password:
        rawcredentials = configparser.RawConfigParser()
        if credentials_path is not None:
            rawcredentials.read(credentials_path)
        password = option_with_default(rawcredentials.get, "plain_text_auth", "password", password_from_cqlshrc)
    return username, password


def main():
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("--argv-file", required=True)
    parser.add_argument("--status-file", required=True)
    args = parser.parse_args()
    raw = open(args.argv_file, "rb").read()
    argv = [part.decode() for part in raw.split(b"\0") if part]
    username, password = resolve(argv)
    expect_user = os.environ.get("CQLSH_STUB_EXPECT_USER", "")
    expect_password = os.environ.get("CQLSH_STUB_EXPECT_PASSWORD", "")
    status = "ok" if username == expect_user and password == expect_password and expect_password != "" else "mismatch"
    with open(args.status_file, "w", encoding="utf-8") as fh:
        fh.write(status)


if __name__ == "__main__":
    main()
PY
    chmod 700 "${RESOLVER}"
}

oneTimeTearDown() {
    rm -f "${RESOLVER}"
}

write_argv_file() {
    local dest="$1"
    shift
    printf '%s\0' "$@" > "${dest}"
    chmod 600 "${dest}"
}

assert_resolution() {
    local expected_status="$1"
    shift
    local argv_file status_file status
    argv_file="$(mktemp)"
    status_file="$(mktemp)"
    write_argv_file "${argv_file}" "$@"
    CQLSH_STUB_EXPECT_USER="${PLACEHOLDER_USER}" \
        CQLSH_STUB_EXPECT_PASSWORD="${PLACEHOLDER_PASSWORD}" \
        python3 "${RESOLVER}" --argv-file "${argv_file}" --status-file "${status_file}"
    status="$(cat "${status_file}")"
    rm -f "${argv_file}" "${status_file}"
    assertEquals "cqlsh 5.0.9 resolution status" "${expected_status}" "${status}"
}

testResolverUsesCommandLinePassword() {
    assert_resolution ok \
        127.0.0.1 9042 -u "${PLACEHOLDER_USER}" -p "${PLACEHOLDER_PASSWORD}" -e "describe keyspaces"
}

testResolverUsesSecureCredentialsFile() {
    local home creds
    home="$(mktemp -d)"
    mkdir -p "${home}/.cassandra"
    creds="${home}/.cassandra/credentials"
    cat > "${creds}" << EOF
[plain_text_auth]
username = ${PLACEHOLDER_USER}
password = ${PLACEHOLDER_PASSWORD}
EOF
    chmod 600 "${creds}"
    HOME="${home}" assert_resolution ok 127.0.0.1 9042
    rm -rf "${home}"
}

testResolverIgnoresInsecureCredentialsFile() {
    local home creds
    home="$(mktemp -d)"
    mkdir -p "${home}/.cassandra"
    creds="${home}/.cassandra/credentials"
    cat > "${creds}" << EOF
[plain_text_auth]
username = ${PLACEHOLDER_USER}
password = ${PLACEHOLDER_PASSWORD}
EOF
    chmod 644 "${creds}"
    # cqlsh drops a credentials file that is group- or other-readable and
    # then finds no password (util.py is_file_secure, cqlshmain.py 2130-2140).
    HOME="${home}" assert_resolution mismatch 127.0.0.1 9042
    rm -rf "${home}"
}

testResolverUsesCqlshrcWhenCredentialsFileMissing() {
    local home
    home="$(mktemp -d)"
    mkdir -p "${home}/.cassandra"
    cat > "${home}/.cassandra/cqlshrc" << EOF
[authentication]
username = ${PLACEHOLDER_USER}
password = ${PLACEHOLDER_PASSWORD}
EOF
    chmod 600 "${home}/.cassandra/cqlshrc"
    HOME="${home}" assert_resolution ok --ssl 127.0.0.1 9042 -e "show version"
    rm -rf "${home}"
}

# shellcheck disable=SC2317
secret_in_file() {
    local file="$1"
    PLACEHOLDER_PASSWORD="${PLACEHOLDER_PASSWORD}" python3 -c '
import os, sys
data = open(sys.argv[1], "rb").read()
secret = os.environ["PLACEHOLDER_PASSWORD"].encode()
sys.exit(0 if secret in data else 1)
' "${file}"
}

file_exposes_secret() {
    local file="$1"
    local mode bits
    if [[ ! -f "${file}" ]]; then
        return 1
    fi
    if ! secret_in_file "${file}"; then
        return 1
    fi
    mode="$(stat -c '%a' -- "${file}")"
    bits=$((8#${mode}))
    if (( (bits & 8#044) != 0 )); then
        return 0
    fi
    if sudo -n -u nobody cat -- "${file}" >/dev/null 2>&1; then
        return 0
    fi
    return 1
}

scan_tree_for_exposed_secret() {
    local root="$1"
    local leaks="$2"
    [[ -d "${root}" ]] || return 0
    local file
    while IFS= read -r -d '' file; do
        if file_exposes_secret "${file}"; then
            echo "password file is readable by another user: ${file}" >> "${leaks}"
        fi
    done < <(find "${root}" -type f -print0)
}

testInstallerPasswordIsNotReadableByAnotherUser() {
    if ! sudo -n -u nobody true >/dev/null 2>&1; then
        fail "need passwordless sudo to read process state as another local user"
        return
    fi

    local work home product_tmp cwd stub_dir
    work="$(mktemp -d)"
    home="$(mktemp -d)"
    product_tmp="$(mktemp -d)"
    cwd="$(mktemp -d)"
    stub_dir="$(mktemp -d)"
    # World-traversable directories so a mode 0644 credential file is
    # readable by another user. A mode 0600 file in the same directory is not.
    chmod 755 "${home}" "${product_tmp}" "${cwd}"

    local leaks kinds
    leaks="${work}/leaks"
    kinds="${work}/kinds"
    : > "${leaks}"
    : > "${kinds}"

    cat > "${work}/cqlsh" << EOF
#!/usr/bin/env bash
pid=\$\$
printf '%s\0' "\$@" > "${stub_dir}/argv.\${pid}"
chmod 600 "${stub_dir}/argv.\${pid}"
echo "\${pid}" > "${stub_dir}/ready.\${pid}"
while [[ ! -f "${stub_dir}/release.\${pid}" ]]; do
    sleep 0.05
done
python3 "${RESOLVER}" --argv-file "${stub_dir}/argv.\${pid}" --status-file "${stub_dir}/status.\${pid}"
status="\$(cat "${stub_dir}/status.\${pid}")"
if [[ "\${status}" != ok ]]; then
    exit 1
fi
joined="\$*"
if [[ "\${joined}" == *"describe keyspaces"* ]]; then
    n=0
    if [[ -f "${stub_dir}/describe.count" ]]; then
        n="\$(cat "${stub_dir}/describe.count")"
    fi
    n=\$((n + 1))
    echo "\${n}" > "${stub_dir}/describe.count"
    if [[ "\${n}" -eq 1 ]]; then
        exit 1
    fi
    exit 0
fi
if [[ "\${joined}" == *"show version"* ]]; then
    echo "[cqlsh 5.0.1 | Cassandra 4.1.2 | CQL spec 3.4.6 | Native protocol v4]"
    exit 0
fi
cat >/dev/null || true
exit 0
EOF
    chmod 700 "${work}/cqlsh"

    cat > "${work}/schema.sh" << 'EOF'
#!/usr/bin/env bash
echo "CREATE KEYSPACE placeholder WITH REPLICATION = {'class': 'SimpleStrategy', 'replication_factor': 1};"
EOF
    chmod 700 "${work}/schema.sh"

    (
        cd "${cwd}" || exit 1
        HOME="${home}" \
            TMPDIR="${product_tmp}" \
            CQLSH_STUB_EXPECT_USER="${PLACEHOLDER_USER}" \
            CQLSH_STUB_EXPECT_PASSWORD="${PLACEHOLDER_PASSWORD}" \
            CQLSH="${work}/cqlsh" \
            SCHEMA_SCRIPT="${work}/schema.sh" \
            CQLSH_HOST="127.0.0.1" \
            CQLSH_PORT="9042" \
            CASSANDRA_WAIT_TIMEOUT="5" \
            CASSANDRA_USERNAME="${PLACEHOLDER_USER}" \
            CASSANDRA_PASSWORD="${PLACEHOLDER_PASSWORD}" \
            MODE="test" \
            DATACENTER="dc1" \
            KEYSPACE="jaeger_v1_dc1" \
            bash "${DOCKER_SH}"
    ) > "${work}/stdout" 2> "${work}/stderr" &
    local docker_pid=$!

    local deadline=$((SECONDS + 20))
    local unobservable=0
    while (( SECONDS < deadline )); do
        local ready pid cmdline_copy ps_out env_copy arg
        for ready in "${stub_dir}"/ready.*; do
            [[ -e "${ready}" ]] || continue
            pid="${ready##*.}"
            [[ -f "${stub_dir}/handled.${pid}" ]] && continue
            if [[ ! -r "/proc/${pid}/cmdline" ]]; then
                echo "cqlsh pid ${pid} exited before its command line could be read" >> "${leaks}"
                touch "${stub_dir}/handled.${pid}"
                continue
            fi
            cmdline_copy="${stub_dir}/cmdline.${pid}"
            # Redirect as the test user. nobody cannot write into the mode-0700 stub directory.
            # shellcheck disable=SC2024
            if ! sudo -n -u nobody cat "/proc/${pid}/cmdline" > "${cmdline_copy}" 2> "${stub_dir}/cmdline.${pid}.err"; then
                echo "another user could not read /proc/${pid}/cmdline" >> "${leaks}"
                unobservable=1
            elif secret_in_file "${cmdline_copy}"; then
                if secret_in_file_kind_describe "${cmdline_copy}"; then
                    echo "password visible in cqlsh command line during describe keyspaces" >> "${leaks}"
                elif secret_in_file_kind_version "${cmdline_copy}"; then
                    echo "password visible in cqlsh command line during show version" >> "${leaks}"
                else
                    echo "password visible in cqlsh command line during schema apply" >> "${leaks}"
                fi
            fi
            if python3 -c 'import sys; data=open(sys.argv[1],"rb").read(); sys.exit(0 if b"describe keyspaces" in data else 1)' "${cmdline_copy}" 2>/dev/null; then
                echo describe >> "${kinds}"
            elif python3 -c 'import sys; data=open(sys.argv[1],"rb").read(); sys.exit(0 if b"show version" in data else 1)' "${cmdline_copy}" 2>/dev/null; then
                echo version >> "${kinds}"
            else
                echo schema >> "${kinds}"
            fi
            ps_out="${stub_dir}/ps.${pid}"
            # shellcheck disable=SC2024
            if sudo -n -u nobody ps -ww -p "${pid}" -o args= > "${ps_out}" 2>/dev/null; then
                if secret_in_file "${ps_out}"; then
                    echo "password visible in ps output for cqlsh pid ${pid}" >> "${leaks}"
                fi
            fi
            env_copy="${stub_dir}/environ.${pid}"
            # shellcheck disable=SC2024
            if sudo -n -u nobody cat "/proc/${pid}/environ" > "${env_copy}" 2>/dev/null; then
                if secret_in_file "${env_copy}"; then
                    echo "password visible in cqlsh environment via /proc/${pid}/environ" >> "${leaks}"
                fi
            fi
            if [[ -f "${cmdline_copy}" ]]; then
                while IFS= read -r -d '' arg; do
                    if [[ -f "${arg}" ]] && file_exposes_secret "${arg}"; then
                        echo "password file named on the cqlsh command line is readable by another user: ${arg}" >> "${leaks}"
                    fi
                done < "${cmdline_copy}"
            fi
            scan_tree_for_exposed_secret "${home}" "${leaks}"
            scan_tree_for_exposed_secret "${product_tmp}" "${leaks}"
            scan_tree_for_exposed_secret "${cwd}" "${leaks}"
            touch "${stub_dir}/release.${pid}"
            local waits=0
            while [[ ! -f "${stub_dir}/status.${pid}" && ${waits} -lt 50 ]]; do
                sleep 0.05
                waits=$((waits + 1))
            done
            if [[ ! -f "${stub_dir}/status.${pid}" ]]; then
                echo "cqlsh pid ${pid} did not report whether it resolved the password" >> "${leaks}"
            elif [[ "$(cat "${stub_dir}/status.${pid}")" != ok ]]; then
                echo "cqlsh pid ${pid} did not receive the password through a Cassandra 5.0.9 cqlsh channel" >> "${leaks}"
            fi
            touch "${stub_dir}/handled.${pid}"
        done
        if ! kill -0 "${docker_pid}" 2>/dev/null; then
            break
        fi
        sleep 0.05
    done

    local docker_rc=0
    if kill -0 "${docker_pid}" 2>/dev/null; then
        kill "${docker_pid}" 2>/dev/null || true
        pkill -P "${docker_pid}" 2>/dev/null || true
        docker_rc=124
    fi
    wait "${docker_pid}" || docker_rc=$?

    scan_tree_for_exposed_secret "${home}" "${leaks}"
    scan_tree_for_exposed_secret "${product_tmp}" "${leaks}"
    scan_tree_for_exposed_secret "${cwd}" "${leaks}"

    local stdout
    stdout="$(cat "${work}/stdout")"
    assertContains "wait loop connected" "${stdout}" "Cassandra connection established."
    assertContains "version query ran" "${stdout}" "Cassandra version detected:"
    assertContains "schema apply finished" "${stdout}" "Schema generated."
    assertEquals "docker.sh exit status" "0" "${docker_rc}"
    assertEquals "describe keyspaces invocations" "2" "$(grep -c '^describe$' "${kinds}" || true)"
    assertEquals "show version invocations" "1" "$(grep -c '^version$' "${kinds}" || true)"
    assertEquals "schema apply invocations" "1" "$(grep -c '^schema$' "${kinds}" || true)"
    if [[ "${unobservable}" -ne 0 ]]; then
        fail "could not observe cqlsh command lines as another user"
    fi
    if [[ -s "${leaks}" ]]; then
        fail "$(cat "${leaks}")"
    fi

    rm -rf "${work}" "${home}" "${product_tmp}" "${cwd}" "${stub_dir}"
}

secret_in_file_kind_describe() {
    python3 -c 'import sys; data=open(sys.argv[1],"rb").read(); sys.exit(0 if b"describe keyspaces" in data else 1)' "$1"
}

secret_in_file_kind_version() {
    python3 -c 'import sys; data=open(sys.argv[1],"rb").read(); sys.exit(0 if b"show version" in data else 1)' "$1"
}

# shellcheck disable=SC1091
source "${SHUNIT2}/shunit2"
