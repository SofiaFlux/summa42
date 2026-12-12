#!/usr/bin/env python3
"""Gate for the docs-only fast path in CI.

Reads changed file paths (one per line) from stdin or from a file given with
--files-from, and exits 0 only when the list is non-empty and every path is a
Markdown file under docs/ (``docs/**/*.md``). Anything else — a script, a
workflow file, a Markdown file outside docs/, an uppercase extension, or an
empty list — exits 1 (fail closed).

An empty list is deliberately a failure: an empty-commit CI retrigger must
re-run the full suite, not take the fast path.

Usage in CI (see .github/workflows/ci.yml, job ``changes``):

    git diff --name-only <base> <head> | python3 scripts/check_docs_only.py
"""

import argparse
import re
import sys

# Only lowercase .md files strictly under docs/. No bare "docs" entry, no
# .MD, no files at the repository root.
DOCS_MD_RE = re.compile(r"^docs/.+\.md$")


def is_docs_only(paths):
    """True only for a non-empty list of docs/*.md paths."""
    if not paths:
        return False
    return all(DOCS_MD_RE.match(p) for p in paths)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Fail unless every changed file is a Markdown file under docs/."
    )
    parser.add_argument(
        "--files-from",
        metavar="FILE",
        help="read file paths (one per line) from FILE instead of stdin",
    )
    args = parser.parse_args(argv)

    if args.files_from:
        with open(args.files_from, encoding="utf-8") as fh:
            lines = fh.read().splitlines()
    else:
        lines = sys.stdin.read().splitlines()
    paths = [line.strip() for line in lines if line.strip()]
    if is_docs_only(paths):
        return 0
    for path in paths:
        if not DOCS_MD_RE.match(path):
            print(f"not docs-only: {path}", file=sys.stderr)
    if not paths:
        print("not docs-only: empty file list", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
