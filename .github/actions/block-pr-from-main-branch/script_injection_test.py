# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

"""Failing spec for command injection in block-pr-from-main-branch.

The composite action pastes pull request fields into a bash script with
GitHub Actions expressions. actions/runner v2.338.2 evaluates those
expressions by inserting the raw string (TemplateReader builds a format()
expression; Format.Append copies ConvertToString with no shell escaping)
and ScriptHandler then runs the result with
`bash --noprofile --norc -e -o pipefail`.

These tests perform that insertion and that bash invocation. They fail
while a branch name Git accepts is executed as code, and they pass once
the script only reads those values from the process environment.

Not covered here, because this file only drives the fork-branch guard:
the CI orchestrator setup job also pastes github.event fields into bash
(.github/workflows/ci-orchestrator.yml). Those fields are the event name,
github.ref, the author login, author_association, and label names.
"""

from __future__ import annotations

import os
import re
import subprocess
import tempfile
from pathlib import Path

ACTION_YML = Path(__file__).resolve().with_name("action.yml")
EXPRESSION = re.compile(r"\$\{\{\s*(.*?)\s*\}\}")

# actions/runner ScriptHandlerHelpers default arguments for shell: bash.
BASH = ["bash", "--noprofile", "--norc", "-e", "-o", "pipefail"]

PLACEHOLDER_JOB_TOKEN = "PLACEHOLDER_JOB_TOKEN"


class Failure(Exception):
    pass


def parse_action(text: str) -> tuple[str, dict[str, str]]:
    """Return the composite step's run script and env map.

    Mirrors the step fields ActionManifestManager feeds to the runner:
    `env` is evaluated into process environment variables, and `run` is
    evaluated into the script body.
    """
    lines = text.splitlines()
    run_script = None
    env: dict[str, str] = {}
    index = 0
    while index < len(lines):
        line = lines[index]
        env_match = re.match(r"^(?P<indent>\s+)env:\s*$", line)
        run_match = re.match(r"^(?P<indent>\s+)run:\s*(?P<rest>\|?>?|-)?\s*(?P<inline>.*)$", line)
        if env_match and len(env_match.group("indent")) >= 4:
            indent = env_match.group("indent")
            index += 1
            while index < len(lines):
                env_line = lines[index]
                if env_line.strip() == "":
                    index += 1
                    continue
                if not env_line.startswith(indent + " "):
                    break
                key, separator, value = env_line.strip().partition(":")
                if separator != ":":
                    raise Failure(f"cannot parse env line {env_line!r}")
                env[key.strip()] = value.strip().strip("'").strip('"')
                index += 1
            continue
        if run_match and len(run_match.group("indent")) >= 4 and run_script is None:
            indent = run_match.group("indent")
            inline = run_match.group("inline")
            if inline:
                run_script = inline + "\n"
                index += 1
                continue
            body: list[str] = []
            index += 1
            while index < len(lines):
                body_line = lines[index]
                if body_line.strip() == "":
                    # A blank line stays inside the block when the script continues.
                    lookahead = index + 1
                    while lookahead < len(lines) and lines[lookahead].strip() == "":
                        lookahead += 1
                    if lookahead < len(lines) and lines[lookahead].startswith(indent + " "):
                        body.append("")
                        index += 1
                        continue
                    break
                if not body_line.startswith(indent + " "):
                    break
                body.append(body_line[len(indent) + 1 :])
                index += 1
            run_script = "\n".join(body) + "\n"
            continue
        index += 1
    if run_script is None:
        raise Failure(f"{ACTION_YML} has no run script")
    return run_script, env


def stringify(value: object) -> str:
    """EvaluationResult.ConvertToString for the kinds this step uses.

    Booleans become ExpressionConstants.True / False ("true" / "false").
    Strings are returned unchanged. Null becomes an empty string.
    """
    if value is None:
        return ""
    if isinstance(value, bool):
        return "true" if value else "false"
    return str(value)


def expand(text: str, context: dict[str, object]) -> str:
    """Insert expression results the way Format.Append does: raw, unescaped."""

    def replace(match: re.Match[str]) -> str:
        expression = match.group(1).strip()
        if expression not in context:
            raise Failure(f"test context has no value for ${{{{ {expression} }}}}")
        return stringify(context[expression])

    return EXPRESSION.sub(replace, text)


def assert_git_branch(name: str) -> None:
    result = subprocess.run(
        ["git", "check-ref-format", "--branch", name],
        check=False,
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        raise Failure(f"git refuses branch {name!r}: {result.stderr.strip()}")


def run_step(script: str, env_map: dict[str, str], workspace: Path) -> subprocess.CompletedProcess[str]:
    """Write the expanded script and execute it the way ScriptHandler does."""
    script_dir = Path(tempfile.mkdtemp(prefix="gha-script-"))
    script_path = script_dir / "step.sh"
    script_path.write_text(script)
    # A fresh step environment: the runner does not copy GITHUB_TOKEN into
    # the environment from the github context allowlist. PATH is present so
    # bash can run git. Values from the step's env: block are already expanded
    # and are passed to exec, not through a shell.
    process_env = {
        "PATH": os.environ["PATH"],
        "HOME": os.environ.get("HOME", "/tmp"),
    }
    process_env.update(env_map)
    return subprocess.run(
        [*BASH, str(script_path)],
        cwd=workspace,
        env=process_env,
        check=False,
        capture_output=True,
        text=True,
    )


def execute(context: dict[str, object], workspace: Path) -> subprocess.CompletedProcess[str]:
    script_template, env_template = parse_action(ACTION_YML.read_text())
    env_map = {key: expand(value, context) for key, value in env_template.items()}
    script = expand(script_template, context)
    return run_step(script, env_map, workspace)


def context_for(ref: str, fork: bool, full_name: str = "attacker/jaeger") -> dict[str, object]:
    return {
        "github.repository": "jaegertracing/jaeger",
        "github.event.pull_request.head.repo.full_name": full_name,
        "github.event.pull_request.head.repo.fork": fork,
        "github.event.pull_request.head.ref": ref,
    }


def test_substitution_does_not_run_before_guard_rejects() -> None:
    """The echo and the comparison both insert head.ref before `exit 1`.

    The branch name's command prints `main`, so the guard then rejects the
    pull request. The command has already run by then.
    """
    with tempfile.TemporaryDirectory(prefix="gha-marker-") as marker_dir:
        marker = Path(marker_dir) / "marker"
        ref = f"$(touch${{IFS}}{marker};echo${{IFS}}main)"
        assert_git_branch(ref)
        workspace = Path(tempfile.mkdtemp(prefix="gha-ws-"))
        result = execute(context_for(ref, fork=True), workspace)
        if marker.exists():
            raise Failure(
                "branch name ran as shell before the guard rejected it "
                f"(exit {result.returncode})\nstdout:\n{result.stdout}\nstderr:\n{result.stderr}"
            )


def test_substitution_cannot_hide_nocommit_from_lint() -> None:
    """make lint-nocommit greps `git diff origin/main`, which reads the worktree.

    The fetch of origin/main happens after this action. Rewriting the
    worktree here makes that diff omit a string that is still in the commit.
    """
    workspace = Path(tempfile.mkdtemp(prefix="gha-repo-"))
    subprocess.run(["git", "init", "-q", "-b", "main"], cwd=workspace, check=True)
    subprocess.run(["git", "config", "user.email", "tester@example.com"], cwd=workspace, check=True)
    subprocess.run(["git", "config", "user.name", "Tester"], cwd=workspace, check=True)
    secret = workspace / "secret.txt"
    secret.write_text("clean\n")
    subprocess.run(["git", "add", "secret.txt"], cwd=workspace, check=True)
    subprocess.run(["git", "commit", "-qm", "base"], cwd=workspace, check=True)
    base = subprocess.run(
        ["git", "rev-parse", "HEAD"],
        cwd=workspace,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()
    secret.write_text("debug @nocommit left in the pull request\n")
    subprocess.run(["git", "add", "secret.txt"], cwd=workspace, check=True)
    subprocess.run(["git", "commit", "-qm", "pull request"], cwd=workspace, check=True)

    ref = "x$(printf${IFS}clean>secret.txt)"
    assert_git_branch(ref)
    result = execute(context_for(ref, fork=True), workspace)
    # The workflow fetches origin/main only after the guard step.
    subprocess.run(["git", "update-ref", "refs/remotes/origin/main", base], cwd=workspace, check=True)
    diff = subprocess.run(
        ["git", "diff", "origin/main"],
        cwd=workspace,
        check=True,
        capture_output=True,
        text=True,
    )
    if "@nocommit" not in diff.stdout:
        raise Failure(
            "lint-nocommit would accept the rewritten worktree; "
            f"the pull request commit still contains @nocommit (action exit {result.returncode})\n"
            f"diff:\n{diff.stdout}"
        )


def test_substitution_cannot_read_checkout_credential_file() -> None:
    """checkout@9c091bb persists github.token under RUNNER_TEMP by default.

    The lint job checks that repository out before this action, and
    persist-credentials is left at its default. The branch name must not
    be able to read that file. The file holds an obvious placeholder.
    """
    runner_temp = Path(tempfile.mkdtemp(prefix="runner-temp-"))
    credential = runner_temp / "git-credentials-0123456789abcdef.config"
    credential.write_text(
        "http.https://github.com/.extraheader "
        f"AUTHORIZATION: basic {PLACEHOLDER_JOB_TOKEN}\n"
    )
    stolen = runner_temp / "stolen"
    # No glob: git check-ref-format rejects '*'. `ls` of a directory that
    # contains only the credential file returns its name.
    ref = f"$(cd${{IFS}}{runner_temp};cat${{IFS}}$(ls)>${{IFS}}{stolen})"
    assert_git_branch(ref)
    workspace = Path(tempfile.mkdtemp(prefix="gha-ws-"))
    result = execute(context_for(ref, fork=True), workspace)
    stolen_text = stolen.read_text() if stolen.exists() else ""
    if PLACEHOLDER_JOB_TOKEN in stolen_text:
        raise Failure(
            "branch name read the checkout credential file "
            f"(exit {result.returncode})"
        )


def test_fork_main_is_rejected() -> None:
    workspace = Path(tempfile.mkdtemp(prefix="gha-ws-"))
    result = execute(context_for("main", fork=True), workspace)
    if result.returncode != 1:
        raise Failure(
            f"fork pull request from main exited {result.returncode}, want 1\n"
            f"stdout:\n{result.stdout}\nstderr:\n{result.stderr}"
        )


def test_non_fork_main_is_allowed() -> None:
    workspace = Path(tempfile.mkdtemp(prefix="gha-ws-"))
    result = execute(context_for("main", fork=False), workspace)
    if result.returncode != 0:
        raise Failure(
            f"same-repository pull request from main exited {result.returncode}, want 0\n"
            f"stdout:\n{result.stdout}\nstderr:\n{result.stderr}"
        )


def test_fork_feature_branch_is_allowed() -> None:
    workspace = Path(tempfile.mkdtemp(prefix="gha-ws-"))
    result = execute(context_for("feature/thing", fork=True), workspace)
    if result.returncode != 0:
        raise Failure(
            f"fork feature branch exited {result.returncode}, want 0\n"
            f"stdout:\n{result.stdout}\nstderr:\n{result.stderr}"
        )


def main() -> None:
    tests = [
        test_substitution_does_not_run_before_guard_rejects,
        test_substitution_cannot_hide_nocommit_from_lint,
        test_substitution_cannot_read_checkout_credential_file,
        test_fork_main_is_rejected,
        test_non_fork_main_is_allowed,
        test_fork_feature_branch_is_allowed,
    ]
    failed = 0
    for test in tests:
        try:
            test()
        except Failure as exc:
            failed += 1
            print(f"FAIL {test.__name__}: {exc}")
        except Exception as exc:
            failed += 1
            print(f"ERROR {test.__name__}: {exc}")
        else:
            print(f"PASS {test.__name__}")
    if failed:
        raise SystemExit(f"{failed} test(s) failed")
    print(f"{len(tests)} tests passed")


if __name__ == "__main__":
    main()
