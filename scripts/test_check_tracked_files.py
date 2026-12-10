"""Tests of check_tracked_files.py and of the ignore rules that go with it."""

import contextlib
import io
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import check_tracked_files  # noqa: E402


class TrackedFiles(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = tmp.name
        self.git("init", "-q")

    def git(self, *args):
        return subprocess.run(["git", "-c", "core.excludesFile=" + os.devnull, *args],
                              cwd=self.root, check=True, capture_output=True, text=True).stdout

    def write(self, path, size=1):
        file = os.path.join(self.root, path)
        os.makedirs(os.path.dirname(file), exist_ok=True)
        with open(file, "wb") as f:
            f.write(b"x" * size)

    def check(self):
        """Tracks everything written, ignored or not, and runs the check."""
        self.git("add", "-f", "-A")
        errors = io.StringIO()
        with contextlib.redirect_stderr(errors):
            status = check_tracked_files.main(self.root)
        return status, errors.getvalue()

    def test_source_files_up_to_the_limit_pass(self):
        for path in ("src/target.go", "cmd/target_test.go", "target.go", "docs/node_modules.md"):
            self.write(path)
        self.write("data/at-limit.bin", check_tracked_files.MAX_BYTES)
        self.assertEqual(self.check(), (0, ""))

    def test_build_output_is_named(self):
        paths = ("x/target/a", "target-old/a", "web/node_modules/a.js", "a/b.o", "l.rlib", "m.rmeta")
        for path in paths:
            self.write(path)
        status, errors = self.check()
        self.assertEqual(status, 1)
        for path in paths:
            self.assertIn(f"build output: {path!r}", errors)

    def test_large_file_is_named(self):
        self.write("data/big file.bin", check_tracked_files.MAX_BYTES + 1)
        status, errors = self.check()
        self.assertEqual(status, 1)
        self.assertIn("larger than 5 MB: 'data/big file.bin'", errors)

    def test_build_output_is_ignored_at_any_level(self):
        shutil.copy(os.path.join(check_tracked_files.ROOT, ".gitignore"), self.root)
        for path in ("x/target/a", "deep/er/target-old/a", "web/node_modules/a.js", "a/b.o", "x/l.rlib", "x/m.rmeta"):
            self.write(path)
        self.write("src/target.go")
        untracked = self.git("ls-files", "--others", "--exclude-standard").splitlines()
        self.assertEqual(untracked, [".gitignore", "src/target.go"])


if __name__ == "__main__":
    unittest.main()
