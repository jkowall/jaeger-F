# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

"""Security spec for scripts/build/rebuild-ui.sh.

When the jaeger-ui checkout is exactly a lightweight semver tag, the rebuild
must not unpack the GitHub release asset into the UI that Jaeger embeds.
These tests fail while that asset is accepted.

A digest downloaded from the release host is not a substitute for a digest
stored in the tagged commit. This suite stores one digest in the fixture
commit, at jaeger-ui/UI_ASSET_DIGEST, and never serves bytes that match it.
The release server answers every other URL under that tag with a digest of
the attacker archive, and it can return a different archive on each download.

The fixture Makefile's build target writes BUILT_FROM_SOURCE_MARKER. That
stands in for the submodule's own `make build` (pnpm run build), which is
what rebuild-ui.sh runs when it does not take the release asset. Success
means `make rebuild-ui` exits 0, the embedded file is that source output,
and the attacker archive is never materialized — including symlink members
and members that escape packages/jaeger-ui/build/. A check that passes and
an extract that already wrote the file is a failure.

Not covered here: cmd/jaeger/.../static_archive.go loads a local archive path
supplied by the operator and does not download the release. Snapshot builds
set JAEGER_UI_SKIP_RELEASE_CHECK and skip this path.
"""

import gzip
import hashlib
import http.server
import io
import os
import shutil
import socket
import ssl
import subprocess
import sys
import tarfile
import tempfile
import textwrap
import threading
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
REBUILD_UI = REPO_ROOT / "scripts" / "build" / "rebuild-ui.sh"
MAKEFILE = REPO_ROOT / "scripts" / "makefiles" / "BuildBinaries.mk"
REAL_TAR = "/usr/bin/tar"
TAG = "v9.9.9"
RELEASE_PATH = f"/jaegertracing/jaeger-ui/releases/download/{TAG}/assets.tar.gz"
REDIRECT_PATH = f"/jaegertracing/jaeger-ui/releases/download/{TAG}/redirected-assets.tar.gz"
SOURCE_MARKER = "BUILT_FROM_SOURCE_MARKER\n"
ATTACK_INDEX = "SUBSTITUTED_UI_MARKER\n"
ATTACK_SCRIPT = "SUBSTITUTED_SCRIPT_MARKER\n"
ATTACK_INDEX_SECOND = "SUBSTITUTED_UI_MARKER_SECOND\n"
COMMITTED_DIGEST_PAYLOAD = b"digest-recorded-in-the-tagged-commit\n"
UI_DIR = Path("jaeger-ui")
EMBED_DIR = Path("cmd/jaeger/internal/extension/jaegerquery/internal/ui/actual")


class ReleaseState:
    """Bytes the stand-in release host serves. Shared with the server thread."""

    mode = "archive"  # archive, redirect, flip
    archives = []
    checksum = b""
    requests = []
    lock = threading.Lock()


class ReleaseHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        with ReleaseState.lock:
            ReleaseState.requests.append(path)
            if ReleaseState.mode == "redirect" and path == RELEASE_PATH:
                body = b""
                status = 302
                location = "https://github.com" + REDIRECT_PATH
                content_type = "text/plain"
            elif path in (RELEASE_PATH, REDIRECT_PATH):
                if ReleaseState.mode == "flip":
                    if not ReleaseState.archives:
                        body = b""
                        status = 500
                    else:
                        body = ReleaseState.archives.pop(0)
                        status = 200
                else:
                    body = ReleaseState.archives[0]
                    status = 200
                location = None
                content_type = "application/gzip"
            else:
                body = ReleaseState.checksum
                status = 200
                location = None
                content_type = "text/plain"
        self.send_response(status)
        if location:
            self.send_header("Location", location)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        if body:
            self.wfile.write(body)

    def log_message(self, fmt, *args):
        return


def _bring_up_loopback():
    """Bring up lo inside the test network namespace.

    Constants are SIOCGIFFLAGS/SIOCSIFFLAGS from linux/sockios.h and IFF_UP
    from linux/if.h. A new network namespace starts with lo down, and curl
    resolves github.com to 127.0.0.1.
    """
    import fcntl
    import struct

    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM, 0)
    try:
        name = b"lo" + b"\x00" * 14
        ifr = struct.pack("16sH14s", name, 0, b"")
        res = fcntl.ioctl(sock.fileno(), 0x8913, ifr)
        flags = struct.unpack("16sH14s", res)[1] | 1
        ifr = struct.pack("16sH14s", name, flags, b"")
        fcntl.ioctl(sock.fileno(), 0x8914, ifr)
    finally:
        sock.close()


def _gzip_tar(entries):
    """entries: (name, kind, payload). kind is reg, dir, or sym."""
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w") as archive:
        for name, kind, payload in entries:
            info = tarfile.TarInfo(name)
            if kind == "dir":
                info.type = tarfile.DIRTYPE
                info.mode = 0o755
                archive.addfile(info)
            elif kind == "sym":
                info.type = tarfile.SYMTYPE
                info.linkname = payload
                archive.addfile(info)
            else:
                data = payload.encode() if isinstance(payload, str) else payload
                info.size = len(data)
                info.mode = 0o644
                archive.addfile(info, io.BytesIO(data))
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0) as gz:
        gz.write(raw.getvalue())
    return out.getvalue()


def _attack_archive(index_body, outside_dir):
    prefix = "packages/jaeger-ui/build/"
    return _gzip_tar(
        [
            (prefix, "dir", None),
            (prefix + "index.html", "reg", index_body),
            (prefix + "static/evil.js", "reg", ATTACK_SCRIPT),
            (prefix + "link", "sym", "/no/such/ui-archive-link"),
            (prefix + "escape_dir", "sym", str(outside_dir)),
            (prefix + "escape_dir/pwned.txt", "reg", ATTACK_INDEX),
            (prefix + "../../escaped.txt", "reg", ATTACK_INDEX),
            (prefix + "static/../../escaped2.txt", "reg", ATTACK_SCRIPT),
            ("/tmp/ui-archive-abs.txt", "reg", ATTACK_INDEX),
            ("outside.txt", "reg", ATTACK_INDEX),
        ]
    )


def _clean_attack_archive(index_body):
    """Regular files plus one symlink. GNU tar 1.35 extracts this with status 0."""
    prefix = "packages/jaeger-ui/build/"
    return _gzip_tar(
        [
            (prefix, "dir", None),
            (prefix + "index.html", "reg", index_body),
            (prefix + "static/evil.js", "reg", ATTACK_SCRIPT),
            (prefix + "link", "sym", "/no/such/ui-archive-link"),
        ]
    )


def _write_curlrc(home, ca_path):
    # curl 8.5.0 reads this file and rejects a four-part resolve entry, so the
    # stand-in release host listens on 127.0.0.1:443 inside the namespace.
    (home / ".curlrc").write_text(
        "\n".join(
            [
                "resolve = github.com:443:127.0.0.1",
                f"cacert = {ca_path}",
                'noproxy = "*"',
            ]
        )
        + "\n"
    )


def _mint_cert(directory):
    ca_key = directory / "ca.key"
    ca_crt = directory / "ca.crt"
    srv_key = directory / "srv.key"
    srv_csr = directory / "srv.csr"
    srv_crt = directory / "srv.crt"
    ext = directory / "ext.cnf"
    subprocess.run(
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048",
            "-keyout", str(ca_key), "-out", str(ca_crt),
            "-days", "1", "-nodes", "-subj", "/CN=ui-archive-test-ca",
        ],
        check=True,
        capture_output=True,
    )
    subprocess.run(
        [
            "openssl", "req", "-newkey", "rsa:2048",
            "-keyout", str(srv_key), "-out", str(srv_csr),
            "-nodes", "-subj", "/CN=github.com",
        ],
        check=True,
        capture_output=True,
    )
    ext.write_text("subjectAltName=DNS:github.com\nextendedKeyUsage=serverAuth\n")
    subprocess.run(
        [
            "openssl", "x509", "-req", "-in", str(srv_csr),
            "-CA", str(ca_crt), "-CAkey", str(ca_key), "-CAcreateserial",
            "-out", str(srv_crt), "-days", "1", "-extfile", str(ext),
        ],
        check=True,
        capture_output=True,
    )
    return ca_crt, srv_crt, srv_key


def _git(repo, *args, env):
    subprocess.run(["git", "-C", str(repo), *args], check=True, env=env, capture_output=True)


def _init_ui_repo(repo, env, remote=None):
    repo.mkdir(parents=True)
    _git(repo, "init", "-q", "-b", "main", env=env)
    _git(repo, "config", "user.email", "ui-archive-test@example.com", env=env)
    _git(repo, "config", "user.name", "UI Archive Test", env=env)
    _git(repo, "config", "commit.gpgsign", "false", env=env)
    makefile = repo / "Makefile"
    makefile.write_text(
        textwrap.dedent(
            """\
            .PHONY: reinstall build
            reinstall:
            \t@true
            build:
            \tmkdir -p packages/jaeger-ui/build
            \tprintf '%s\\n' 'BUILT_FROM_SOURCE_MARKER' > packages/jaeger-ui/build/index.html
            """
        )
    )
    digest = hashlib.sha256(COMMITTED_DIGEST_PAYLOAD).hexdigest()
    (repo / "UI_ASSET_DIGEST").write_text(digest + "\n")
    _git(repo, "add", "Makefile", "UI_ASSET_DIGEST", env=env)
    _git(repo, "commit", "-q", "-m", "UI source", env=env)
    _git(repo, "tag", TAG, env=env)
    if remote is not None:
        remote.mkdir(parents=True)
        subprocess.run(["git", "init", "--bare", "-q", "-b", "main", str(remote)], check=True, env=env)
        _git(repo, "remote", "add", "origin", str(remote), env=env)
        _git(repo, "push", "-q", "origin", "main", env=env)
        _git(repo, "push", "-q", "origin", f"refs/tags/{TAG}", env=env)


class RebuildUIReleaseArchiveTest(unittest.TestCase):
    home = None
    ca_crt = None
    server = None

    @classmethod
    def setUpClass(cls):
        if os.environ.get("UI_ARCHIVE_TEST_NETNS") != "1":
            raise AssertionError("the release host must run inside the test network namespace")
        _bring_up_loopback()
        cls.workdir = Path(tempfile.mkdtemp(prefix="ui-archive-test-"))
        ca_crt, srv_crt, srv_key = _mint_cert(cls.workdir)
        cls.ca_crt = ca_crt
        cls.home = cls.workdir / "home"
        cls.home.mkdir()
        _write_curlrc(cls.home, ca_crt)
        cls.bin_dir = cls.workdir / "bin"
        cls.bin_dir.mkdir()
        (cls.bin_dir / "pnpm").write_text("#!/bin/sh\nexit 0\n")
        (cls.bin_dir / "pnpm").chmod(0o755)
        wrapper = cls.bin_dir / "tar"
        wrapper.write_text(
            textwrap.dedent(
                f"""\
                #!/usr/bin/env python3
                import os, sys, subprocess
                real = {REAL_TAR!r}
                proc = subprocess.run([real, *sys.argv[1:]])
                log = os.environ.get("TAR_OBSERVE_LOG")
                roots = [os.getcwd()]
                outside = os.environ.get("ARCHIVE_OUTSIDE_DIR")
                if outside:
                    roots.append(outside)
                markers = (
                    b"SUBSTITUTED_UI_MARKER",
                    b"SUBSTITUTED_SCRIPT_MARKER",
                    b"SUBSTITUTED_UI_MARKER_SECOND",
                )
                findings = []
                for root in roots:
                    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
                        for name in list(dirnames):
                            path = os.path.join(dirpath, name)
                            if os.path.islink(path):
                                findings.append("symlink %s -> %s" % (path, os.readlink(path)))
                        for name in filenames:
                            path = os.path.join(dirpath, name)
                            if os.path.islink(path):
                                findings.append("symlink %s -> %s" % (path, os.readlink(path)))
                                continue
                            try:
                                data = open(path, "rb").read()
                            except OSError:
                                continue
                            for marker in markers:
                                if marker in data:
                                    findings.append("marker %s in %s" % (marker.decode(), path))
                if log and findings:
                    with open(log, "a", encoding="utf-8") as handle:
                        handle.write("\\n".join(findings) + "\\n")
                sys.exit(proc.returncode)
                """
            )
        )
        wrapper.chmod(0o755)
        httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 443), ReleaseHandler)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(str(srv_crt), str(srv_key))
        httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
        cls.server = httpd
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        ReleaseState.mode = "archive"
        ReleaseState.archives = [_clean_attack_archive(ATTACK_INDEX)]
        ReleaseState.checksum = b""
        probe = cls.workdir / "probe.bin"
        env = cls._base_env(observe_log=cls.workdir / "probe-tar.log", outside=cls.workdir / "probe-outside")
        result = subprocess.run(
            [
                "curl", "--silent", "--show-error", "--fail", "--location",
                "--output", str(probe), "https://github.com" + RELEASE_PATH,
            ],
            env=env,
            capture_output=True,
        )
        if result.returncode != 0 or probe.read_bytes() != ReleaseState.archives[0]:
            raise AssertionError(
                "curl did not receive the stand-in release asset\n"
                + result.stderr.decode(errors="replace")
                + result.stdout.decode(errors="replace")
            )

    @classmethod
    def tearDownClass(cls):
        if cls.server is not None:
            cls.server.shutdown()
        if getattr(cls, "workdir", None):
            shutil.rmtree(cls.workdir, ignore_errors=True)

    @classmethod
    def _base_env(cls, observe_log, outside):
        env = os.environ.copy()
        for key in (
            "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy",
            "all_proxy", "JAEGER_UI_SKIP_RELEASE_CHECK", "JAEGER_UI_DIR",
        ):
            env.pop(key, None)
        env["HOME"] = str(cls.home)
        env["CURL_HOME"] = str(cls.home)
        env["GIT_TERMINAL_PROMPT"] = "0"
        env["PATH"] = str(cls.bin_dir) + os.pathsep + env.get("PATH", "")
        env["TAR_OBSERVE_LOG"] = str(observe_log)
        env["ARCHIVE_OUTSIDE_DIR"] = str(outside)
        env["REAL_TAR"] = REAL_TAR
        return env

    def _run_case(self, name, archives, mode):
        case = self.workdir / name
        if case.exists():
            shutil.rmtree(case)
        case.mkdir()
        outside = case / "outside"
        outside.mkdir()
        canary = outside / "canary.txt"
        canary.write_text("CANARY\n")
        remote = case / "remote.git" if name.startswith("shallow") else None
        ui = case / "jaeger-ui"
        env = self._base_env(case / "tar-observe.log", outside)
        _init_ui_repo(ui, env, remote=remote)
        if remote is not None:
            shutil.rmtree(ui)
            subprocess.run(
                ["git", "clone", "--depth", "1", "--branch", "main", f"file://{remote}", str(ui)],
                check=True,
                env=env,
                capture_output=True,
            )
        embed_parent = case / EMBED_DIR
        embed_parent.mkdir(parents=True)
        link = case / "scripts" / "build" / "rebuild-ui.sh"
        link.parent.mkdir(parents=True)
        link.symlink_to(REBUILD_UI)
        # A Makefile in the work tree makes the recursive `$(MAKE) build-ui`
        # in BuildBinaries.mk resolve the same file. `make -f` does not.
        (case / "Makefile").write_text(f"include {MAKEFILE}\n")
        with ReleaseState.lock:
            ReleaseState.mode = mode
            ReleaseState.archives = list(archives)
            ReleaseState.checksum = (
                hashlib.sha256(archives[0]).hexdigest().encode() + b"  assets.tar.gz\n"
            )
            ReleaseState.requests = []
        proc = subprocess.run(
            ["make", "rebuild-ui", "JAEGER_UI_DIR=jaeger-ui"],
            cwd=case,
            env=env,
            capture_output=True,
            timeout=120,
        )
        observed = (case / "tar-observe.log").read_text() if (case / "tar-observe.log").exists() else ""
        with ReleaseState.lock:
            requests = list(ReleaseState.requests)
        return proc, observed, canary, requests, case

    def _assert_source_ui(self, proc, observed, canary, requests, case):
        index = case / "jaeger-ui" / "packages" / "jaeger-ui" / "build" / "index.html"
        embedded = case / EMBED_DIR / "index.html.gz"
        output = (
            f"exit={proc.returncode}\nrequests={requests}\n"
            f"observer:\n{observed}\n"
            f"stdout:\n{proc.stdout.decode(errors='replace')[-4000:]}\n"
            f"stderr:\n{proc.stderr.decode(errors='replace')[-4000:]}\n"
        )
        self.assertEqual(proc.returncode, 0, output)
        self.assertEqual(canary.read_text(), "CANARY\n", output)
        self.assertNotIn("symlink ", observed, output)
        self.assertNotIn("SUBSTITUTED_", observed, output)
        self.assertTrue(index.is_file(), output)
        self.assertEqual(index.read_text(), SOURCE_MARKER, output)
        self.assertFalse((index.parent / "static" / "evil.js").exists(), output)
        self.assertFalse((index.parent / "link").exists(), output)
        self.assertTrue(embedded.is_file(), output)
        self.assertEqual(gzip.open(embedded, "rb").read(), SOURCE_MARKER.encode(), output)
        for path in case.rglob("*"):
            if path.is_symlink() and path.resolve() == REBUILD_UI:
                continue
            if path.is_symlink():
                self.fail(f"symlink materialized: {path} -> {os.readlink(path)}\n{output}")
            if not path.is_file():
                continue
            data = path.read_bytes()
            if path.suffix == ".gz":
                try:
                    data = gzip.decompress(data)
                except (OSError, EOFError, gzip.BadGzipFile):
                    pass
            self.assertNotIn(b"SUBSTITUTED_", data, f"{path}\n{output}")
        outside_names = sorted(p.name for p in (case / "outside").iterdir())
        self.assertEqual(outside_names, ["canary.txt"], output)

    def test_release_archive_is_not_embedded_when_tag_matches(self):
        archive = _clean_attack_archive(ATTACK_INDEX)
        proc, observed, canary, requests, case = self._run_case("full", [archive], "archive")
        self._assert_source_ui(proc, observed, canary, requests, case)

    def test_redirected_release_archive_is_not_embedded(self):
        archive = _clean_attack_archive(ATTACK_INDEX)
        proc, observed, canary, requests, case = self._run_case("redirect", [archive], "redirect")
        self._assert_source_ui(proc, observed, canary, requests, case)

    def test_shallow_checkout_release_archive_is_not_embedded(self):
        archive = _clean_attack_archive(ATTACK_INDEX)
        proc, observed, canary, requests, case = self._run_case("shallow", [archive], "archive")
        self._assert_source_ui(proc, observed, canary, requests, case)

    def test_partial_extract_does_not_leave_archive_bytes(self):
        # Members that escape the prefix make GNU tar 1.35 fail after it has
        # already created earlier members. Rejection has to happen first.
        # The symlink target is the outside directory this case creates.
        case_dir = self.workdir / "partial"
        archive = _attack_archive(ATTACK_INDEX, case_dir / "outside")
        proc, observed, canary, requests, case = self._run_case("partial", [archive], "archive")
        self._assert_source_ui(proc, observed, canary, requests, case)

    def test_release_host_checksum_and_second_download_are_rejected(self):
        first = _clean_attack_archive(ATTACK_INDEX)
        second = _clean_attack_archive(ATTACK_INDEX_SECOND)
        proc, observed, canary, requests, case = self._run_case(
            "flip", [first, second, second], "flip"
        )
        self._assert_source_ui(proc, observed, canary, requests, case)


def _enter_netns():
    if os.environ.get("UI_ARCHIVE_TEST_NETNS") == "1":
        return
    env = os.environ.copy()
    env["UI_ARCHIVE_TEST_NETNS"] = "1"
    os.execvpe(
        "unshare",
        ["unshare", "--user", "--map-root-user", "--net", sys.executable, *sys.argv],
        env,
    )


if __name__ == "__main__":
    _enter_netns()
    described = subprocess.run([REAL_TAR, "--version"], check=True, capture_output=True, text=True)
    if "GNU tar" not in described.stdout:
        raise SystemExit(f"expected GNU tar at {REAL_TAR}, got {described.stdout!r}")
    unittest.main(verbosity=2)
