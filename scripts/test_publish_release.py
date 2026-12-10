"""Tests of publish_release.py, with a stubbed gh on PATH."""

import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import publish_release  # noqa: E402

CHANGELOG = """# Changelog

## Unreleased

- not yet

## v1.2.0

Upgrading: nothing to do.

- queue: a change

## v1.1.0

- an older change
"""
NOTES = "Upgrading: nothing to do.\n\n- queue: a change"

# Records each call; "view" answers from release.json, "create" writes it.
STUB = f"""#!{sys.executable}
import json, os, sys
with open("calls", "a") as f:
    f.write(sys.argv[2] + "\\n")
if os.environ.get("GH_BROKEN") == sys.argv[2]:
    sys.exit("HTTP 502")
if sys.argv[2] == "view":
    if not os.path.exists("release.json"):
        sys.exit("release not found")
    print(open("release.json").read())
elif sys.argv[2] == "create":
    with open("release.json", "w") as f:
        json.dump({{"body": sys.stdin.read(), "args": sys.argv[3:]}}, f)
"""


class PublishRelease(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = tmp.name
        self.write("CHANGELOG.md", CHANGELOG)
        self.write("gh", STUB)
        os.chmod(os.path.join(self.root, "gh"), 0o755)
        path = mock.patch.dict(os.environ, {"PATH": self.root + os.pathsep + os.environ["PATH"]})
        path.start()
        self.addCleanup(path.stop)

    def write(self, name, text):
        with open(os.path.join(self.root, name), "w", encoding="utf-8") as f:
            f.write(text)

    def read(self, name):
        with open(os.path.join(self.root, name), encoding="utf-8") as f:
            return f.read()

    def run_for(self, tag):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            status = publish_release.main([tag], self.root)
        return status, out.getvalue() + err.getvalue()

    def calls(self):
        return self.read("calls").split() if os.path.exists(os.path.join(self.root, "calls")) else []

    def test_without_a_release_it_is_created(self):
        self.assertEqual(self.run_for("v1.2.0"), (0, "published the release v1.2.0\n"))
        release = json.loads(self.read("release.json"))
        self.assertEqual(release["body"], NOTES + "\n")
        self.assertEqual(release["args"], ["v1.2.0", "--title", "v1.2.0", "--notes-file", "-", "--verify-tag"])

    def test_an_identical_release_is_left_alone(self):
        # As the script sends the notes, and with the CRLF line endings GitHub may return.
        body = NOTES + "\n"
        for published in (body, body.replace("\n", "\r\n")):
            self.write("release.json", json.dumps({"body": published}))
            status, output = self.run_for("v1.2.0")
            self.assertEqual(status, 0, output)
            self.assertIn("already exists with these notes", output)
        self.assertEqual(self.calls(), ["view", "view"])

    def test_a_different_release_fails_naming_the_first_line(self):
        for published, difference in (
            (NOTES.replace("a change", "another"), "line 3: CHANGELOG.md has '- queue: a change', the release has '- queue: another'"),
            (NOTES + "\n- more", "line 4: CHANGELOG.md has no such line, the release has '- more'"),
            ("\n" + NOTES, "line 1: CHANGELOG.md has 'Upgrading: nothing to do.', the release has ''"),
            (NOTES + "\n\n", "line 4: CHANGELOG.md has no such line, the release has ''"),
            ("", "line 1: CHANGELOG.md has 'Upgrading: nothing to do.', the release has ''"),
        ):
            release = json.dumps({"body": published})
            self.write("release.json", release)
            status, output = self.run_for("v1.2.0")
            self.assertEqual(status, 1)
            self.assertIn(difference, output)
            self.assertEqual(self.read("release.json"), release)
        self.assertEqual(self.calls(), ["view"] * 5)

    def test_a_missing_section_fails_before_gh(self):
        for tag in ("v9.0.0", "v1.2"):
            self.assertEqual(self.run_for(tag), (1, f"CHANGELOG.md has no section '## {tag}'\n"))
        self.assertEqual(self.calls(), [])

    def test_a_failing_gh_fails(self):
        for command, calls in (("view", ["view"]), ("create", ["view", "view", "create"])):
            with mock.patch.dict(os.environ, {"GH_BROKEN": command}):
                status, output = self.run_for("v1.2.0")
            self.assertEqual(status, 1)
            self.assertIn("HTTP 502", output)
            self.assertEqual(self.calls(), calls)


if __name__ == "__main__":
    unittest.main()
