#!/usr/bin/env python3
"""List the files a CI run changed, for the event that triggered it.

Used by the ``changes`` job in .github/workflows/ci.yml to feed the
docs-only gate (scripts/check_docs_only.py). The list is printed one path
per line on stdout.

Ranges:
- push: ``before...sha`` (the commits the push brought in). A ``before``
  of all zeros (a push that creates a branch) has no determinable range
  and lists nothing.
- workflow_dispatch: ``merge-base(<main-ref>, HEAD)...HEAD`` (the branch's
  diff against main). A dispatch on main itself lists nothing, because
  the merge-base is HEAD.

An empty list is not an error: the docs-only checker fails closed on it,
so the full suite runs. On any git error (or an unknown event) this script
also prints nothing and reports to stderr — the full suite runs instead of
the fast path. It never fails the job: skipping tests is the checker's
decision, not this helper's.
"""

import argparse
import subprocess
import sys


class GitError(Exception):
    """A git command failed or returned something unusable."""


def _git(repo, args):
    try:
        result = subprocess.run(
            ["git", "-C", repo, *args],
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        raise GitError(f"cannot run git: {error}") from error
    if result.returncode != 0:
        detail = result.stderr.strip()
        raise GitError(f"git {' '.join(args)} failed: {detail}")
    return result.stdout


def changed_files(event, *, repo=".", before=None, sha=None,
                  main_ref="origin/main", fetch=False):
    """Changed paths for the event, or [] when the range cannot be made."""
    if event == "push":
        if not before or set(before) <= {"0"}:
            return []
        base, head = before, sha or "HEAD"
    elif event == "workflow_dispatch":
        if fetch:
            remote, _, branch = main_ref.partition("/")
            if not remote or not branch:
                return []
            _git(repo, ["fetch", remote, branch, "--quiet"])
        base = _git(repo, ["merge-base", main_ref, "HEAD"]).strip()
        if not base:
            return []
        head = "HEAD"
    else:
        return []
    out = _git(repo, ["diff", "--name-only", f"{base}...{head}", "--"])
    return [line for line in out.splitlines() if line.strip()]


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Print the files this CI run changed, one per line."
    )
    parser.add_argument(
        "--event", required=True,
        help="GitHub event that triggered the run (push, workflow_dispatch)",
    )
    parser.add_argument("--repo", default=".", help="repository checkout")
    parser.add_argument("--before", default=None, help="push: previous head")
    parser.add_argument("--sha", default=None, help="push: new head")
    parser.add_argument(
        "--main-ref", default="origin/main",
        help="workflow_dispatch: ref to diff the branch against",
    )
    parser.add_argument(
        "--fetch", action="store_true",
        help="workflow_dispatch: fetch the main ref first",
    )
    args = parser.parse_args(argv)
    try:
        paths = changed_files(
            args.event,
            repo=args.repo,
            before=args.before,
            sha=args.sha,
            main_ref=args.main_ref,
            fetch=args.fetch,
        )
    except GitError as error:
        print(f"ci_changed_files: {error}", file=sys.stderr)
        return 0
    for path in paths:
        print(path)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
