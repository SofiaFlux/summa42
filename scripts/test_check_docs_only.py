"""Tests for scripts/check_docs_only.py.

The checker is the gate for the docs-only fast path in CI: it must return
success only when every changed file is a Markdown file under docs/, and
fail closed on anything else (including an empty file list, which is what an
empty-commit retrigger produces and must re-run the full suite).
"""

import subprocess
import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SCRIPT = HERE / "check_docs_only.py"


def run_checker(files):
    """Run the checker with the given file list on stdin; return exit code."""
    proc = subprocess.run(
        [sys.executable, str(SCRIPT)],
        input="\n".join(files) + ("\n" if files else ""),
        text=True,
        capture_output=True,
        check=False,
    )
    return proc.returncode


class TestCheckDocsOnly(unittest.TestCase):
    def test_all_md_under_docs_passes(self):
        self.assertEqual(
            0, run_checker(["docs/superpowers/review/fix-plan.md"])
        )

    def test_nested_md_under_docs_passes(self):
        self.assertEqual(
            0,
            run_checker([
                "docs/superpowers/review/fix-plan.md",
                "docs/architecture/notes/deep/dive.md",
            ]),
        )

    def test_python_script_under_docs_fails(self):
        self.assertNotEqual(
            0,
            run_checker([
                "docs/superpowers/review/fix-plan.md",
                "docs/superpowers/review/helper.py",
            ]),
        )

    def test_md_outside_docs_fails(self):
        self.assertNotEqual(0, run_checker(["README.md"]))

    def test_code_file_fails(self):
        self.assertNotEqual(
            0,
            run_checker([
                "docs/superpowers/review/fix-plan.md",
                "internal/teb/oci.go",
            ]),
        )

    def test_workflow_file_fails(self):
        self.assertNotEqual(
            0, run_checker([".github/workflows/ci.yml"])
        )

    def test_empty_list_fails_closed(self):
        # An empty diff (e.g. an empty-commit CI retrigger) must re-run the
        # full suite, not take the fast path.
        self.assertNotEqual(0, run_checker([]))

    def test_uppercase_extension_fails_closed(self):
        self.assertNotEqual(
            0, run_checker(["docs/superpowers/review/NOTES.MD"])
        )

    def test_bare_docs_dir_entry_fails(self):
        self.assertNotEqual(0, run_checker(["docs"]))


if __name__ == "__main__":
    unittest.main()
