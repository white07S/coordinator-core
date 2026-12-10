#!/usr/bin/env python3
"""Fails, naming each path, when git tracks build output or a very large file.

Reads what git tracks (the index: in a fresh checkout, the commit's tree), not the working copy.
The names and the size limit are the defaults of the runner's push check
(internal/runner/pushcheck.go). Standard library only.
"""

import os
import subprocess
import sys
from fnmatch import fnmatchcase

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
MAX_BYTES = 5 << 20
BUILD_FOLDERS = ("target*", "node_modules")  # against a path's folders
BUILD_FILES = ("*.o", "*.rlib", "*.rmeta")  # against its file name


def tracked(root):
    """(path, size in bytes) of every tracked entry; the size of a submodule is None."""
    listing = subprocess.run(
        ["git", "ls-files", "-z", "--format=%(objectsize)%x09%(path)"],
        cwd=root, check=True, capture_output=True, text=True, errors="surrogateescape",
    ).stdout
    for entry in listing.split("\0")[:-1]:
        size, path = entry.split("\t", 1)
        yield path, None if size.strip() == "-" else int(size)


def problems(files):
    for path, size in files:
        *folders, name = path.split("/")
        if any(fnmatchcase(f, p) for f in folders for p in BUILD_FOLDERS) or any(fnmatchcase(name, p) for p in BUILD_FILES):
            yield f"build output: {path!r}"
        if size is not None and size > MAX_BYTES:
            yield f"larger than 5 MB: {path!r} ({size} bytes)"


def main(root=ROOT):
    found = list(problems(tracked(root)))
    for problem in found:
        print(problem, file=sys.stderr)
    if found:
        print("Untrack these (git rm --cached <path>).", file=sys.stderr)
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main())
