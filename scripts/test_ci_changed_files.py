"""Tests for scripts/ci_changed_files.py.

The helper lists the files a CI run changed, for the event that triggered
it, so the ``changes`` job can feed the docs-only gate. It must return
exactly the files the event brought in, and nothing (fail closed to the full
suite) when the range cannot be determined: a push that creates a branch
(``before`` all zeros), a dispatch on main itself, or an unknown event.
"""

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from ci_changed_files import changed_files  # noqa: E402


def run_git(repo, *args, env=None):
    full_env = dict(os.environ)
    full_env["GIT_AUTHOR_NAME"] = "Test"
    full_env["GIT_AUTHOR_EMAIL"] = "test@example.invalid"
    full_env["GIT_COMMITTER_NAME"] = "Test"
    full_env["GIT_COMMITTER_EMAIL"] = "test@example.invalid"
    if env:
        full_env.update(env)
    subprocess.run(
        ["git", "-C", str(repo), *args],
        check=True,
        capture_output=True,
        text=True,
        env=full_env,
    )


def commit(repo, message, files):
    for name, content in files.items():
        path = Path(repo) / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        run_git(repo, "add", name)
    run_git(repo, "commit", "-q", "-m", message)
    return subprocess.run(
        ["git", "-C", str(repo), "rev-parse", "HEAD"],
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()


class FixtureRepo(unittest.TestCase):
    """A repo with main at two commits and a feature branch off the first."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = Path(self.tmp.name) / "repo"
        self.repo.mkdir()
        run_git(self.repo, "init", "-q", "-b", "main")
        self.c1 = commit(self.repo, "c1", {"README.md": "hi\n"})
        self.c2 = commit(self.repo, "c2", {"docs/guide.md": "guide\n"})
        run_git(self.repo, "checkout", "-q", "-b", "feature", self.c1)
        self.c3 = commit(
            self.repo,
            "c3",
            {"docs/note.md": "note\n", "src/x.py": "x = 1\n"},
        )
        run_git(self.repo, "checkout", "-q", "main")

    def tearDown(self):
        self.tmp.cleanup()


class TestCiChangedFiles(FixtureRepo):
    def test_push_lists_files_since_before(self):
        self.assertEqual(
            ["docs/guide.md"],
            changed_files("push", repo=str(self.repo), before=self.c1, sha=self.c2),
        )

    def test_push_zero_before_lists_nothing(self):
        # A push that creates a branch has before all zeros; the range
        # cannot be determined, so the list is empty and the checker fails
        # closed to the full suite.
        self.assertEqual(
            [],
            changed_files(
                "push", repo=str(self.repo), before="0" * 40, sha=self.c2
            ),
        )

    def test_dispatch_lists_files_since_merge_base_with_main(self):
        run_git(self.repo, "checkout", "-q", "feature")
        self.assertEqual(
            ["docs/note.md", "src/x.py"],
            changed_files(
                "workflow_dispatch", repo=str(self.repo), main_ref="main"
            ),
        )

    def test_dispatch_on_main_lists_nothing(self):
        # Merge-base of main with itself is HEAD, so the diff is empty and
        # the full suite runs.
        self.assertEqual(
            [],
            changed_files(
                "workflow_dispatch", repo=str(self.repo), main_ref="main"
            ),
        )

    def test_dispatch_docs_only_branch_lists_only_docs(self):
        run_git(self.repo, "checkout", "-q", "-b", "docs-only", self.c1)
        commit(self.repo, "docs", {"docs/note.md": "note\n"})
        self.assertEqual(
            ["docs/note.md"],
            changed_files(
                "workflow_dispatch", repo=str(self.repo), main_ref="main"
            ),
        )

    def test_unknown_event_lists_nothing(self):
        self.assertEqual(
            [], changed_files("pull_request", repo=str(self.repo))
        )


if __name__ == "__main__":
    unittest.main()
