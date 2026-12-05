"""Tests of leakscan.py: python3 -B -m unittest discover -s scripts -p 'test_*.py'."""

import os
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import leakscan  # noqa: E402


class LeakScan(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.deny = os.path.join(self.tmp.name, "deny.txt")
        with open(self.deny, "w") as f:
            f.write("# private words\nexample-private.net\nword:host1\ncidr:10.9.0.0/16\nsecret phrase\n")
        os.environ["DENY_LIST_FILE"] = self.deny

    def tearDown(self):
        self.tmp.cleanup()
        os.environ.pop("DENY_LIST_FILE", None)

    def test_clean_message(self):
        self.assertEqual(leakscan.check_message("outbox: retry a lost delivery\n\nSo a slow upstream cannot stall the queue.\n", leakscan.deny_list()), [])

    def test_trailers_and_workers(self):
        for msg in ("x: y\n\nCo-Authored-By: Someone <a@example.com>\n", "x: y\n\nClaude-Session: https://example.com/s\n",
                    "x: y\n\nSigned-off-by: A <a@example.com>\n", "x: y\n\nAgent: claude-worker\n", "x: fixed by codex-worker\n",
                    "x: y\n\nGenerated with [Codex].\n"):
            self.assertNotEqual(leakscan.check_message(msg, leakscan.deny_list()), [], msg)

    def test_subjects_and_body_lines_are_not_trailers(self):
        e = leakscan.deny_list()
        self.assertEqual(leakscan.check_message("agent: hand out one draft at a time\n", e), [])
        self.assertEqual(leakscan.check_message("x: y\n\nAgent: the flag now names it.\nMore text here.\n\nThe end.\n", e), [])
        # A last paragraph with a line that is not a trailer is not a trailer block (as git reads it).
        self.assertEqual(leakscan.check_message("fix: explain options\n\nAgent: selects the agent to run.\nThis setting is optional.\n", e), [])
        self.assertNotEqual(leakscan.check_message("x: y\n\nReviewed-by: A <a@example.com>\nCo-Authored-By: B\n  <b@example.com>\n", e), [])
        # Prose with a trailer git writes itself: git reads it as a trailer block.
        self.assertEqual(len(leakscan.check_message("x: y\n\nSome explanation.\nSigned-off-by: A <a@example.com>\nExample-Session: https://example.com/s\n", e)), 2)
        # A patch's divider after the trailers, and indented prose, as git reads them.
        self.assertNotEqual(leakscan.check_message("fix: example\n\nCo-Authored-By: A <a@example.com>\n\n---\n file | 1 +\n", e), [])
        self.assertEqual(leakscan.check_message("fix: example\n\n  Agent: an indented quote.\n  More prose.\n", e), [])

    def test_a_trailer_key_is_never_repeated(self):
        with open(self.deny, "a") as f:
            f.write("privateword\n")
        found = leakscan.check_message("x: y\n\nPrivateWord-Session: value\n", leakscan.deny_list())
        self.assertIn("a trailer is not allowed: a *-Session trailer", found)
        self.assertFalse(any("privateword" in p.lower() for p in found), found)

    def test_deny_list_entries_by_number(self):
        e = leakscan.deny_list()
        self.assertEqual(leakscan.check_message("docs: see example-private.net\n", e), ["deny-list entry 2"])
        self.assertEqual(leakscan.check_message("runner: start on HOST1\n", e), ["deny-list entry 3"])
        self.assertEqual(leakscan.check_message("runner: host10 is fine\n", e), [])
        self.assertEqual(leakscan.check_message("net: reach 10.9.4.2\n", e), ["deny-list entry 4"])
        self.assertEqual(leakscan.check_message("net: reach 10.8.4.2\n", e), [])
        self.assertEqual(leakscan.check_message("a Secret Phrase here\n", e), ["deny-list entry 5"])

    def test_git_comment_lines_only_in_the_hook(self):
        msg = "x: y\n# example-private.net is git's help text\n# ------------------------ >8 ------------------------\n+ codex-worker\n"
        self.assertEqual(leakscan.check_message(leakscan.editor_text(msg), leakscan.deny_list()), [])
        # A stored message keeps its '#' lines: they are scanned.
        self.assertEqual(leakscan.check_message("x: y\n\n# example-private.net\n", leakscan.deny_list()), ["deny-list entry 2"])

    def test_deny_list_file(self):
        os.environ["DENY_LIST_FILE"] = os.path.join(self.tmp.name, "missing")
        with self.assertRaises(leakscan.ScanError):
            leakscan.deny_list()
        os.environ.pop("DENY_LIST_FILE")
        os.environ["GIT_CONFIG_GLOBAL"] = os.path.join(self.tmp.name, "gitconfig")  # no leakscan.denyList
        os.environ["GIT_CONFIG_NOSYSTEM"] = "1"
        try:
            self.assertIsNone(leakscan.deny_list())
            with open(os.environ["GIT_CONFIG_GLOBAL"], "w") as f:
                f.write("[leakscan]\n\tdenyList = " + self.deny + "\n")
            self.assertEqual(leakscan.check_message("docs: see example-private.net\n", leakscan.deny_list()), ["deny-list entry 2"])
        finally:
            os.environ.pop("GIT_CONFIG_GLOBAL"); os.environ.pop("GIT_CONFIG_NOSYSTEM")
        bad = os.path.join(self.tmp.name, "bad.txt")
        with open(bad, "w") as f:
            f.write("cidr:not-a-range-example-private\n")
        os.environ["DENY_LIST_FILE"] = bad
        with self.assertRaises(leakscan.ScanError) as err:
            leakscan.deny_list()
        self.assertNotIn("example-private", str(err.exception))

    def test_ipv6(self):
        with open(self.deny, "a") as f:
            f.write("cidr:fc00::/7\n")
        e = leakscan.deny_list()
        self.assertEqual(leakscan.check_message("net: reach fd00::1 now\n", e), ["deny-list entry 6"])
        self.assertEqual(leakscan.check_message("net: reach fd00::1.\n", e), ["deny-list entry 6"])
        self.assertEqual(leakscan.check_message("net: reach 2001:db8::1 now\n", e), [])
        with open(self.deny, "a") as f:
            f.write("cidr:::ffff:192.0.2.0/120\n")
        e = leakscan.deny_list()
        self.assertEqual(leakscan.check_message("net: reach [::ffff:192.0.2.1]\n", e), ["deny-list entry 7"])

    def test_tool_authors(self):
        self.assertNotEqual(leakscan.check_ident("author", "Claude <noreply@anthropic.com>", None), [])
        self.assertNotEqual(leakscan.check_ident("author", "Someone <bot@openai.com>", None), [])
        self.assertEqual(leakscan.check_ident("author", "Jane Doe <123+jane@users.noreply.github.com>", None), [])
        self.assertEqual(leakscan.check_ident("author", "Claude Martin <claude@example.com>", None), [])

    def test_findings_never_repeat_private_text(self):
        found = leakscan.check_ident("author", "Codex <ops@example-private.net>", leakscan.deny_list())
        self.assertTrue(found)
        self.assertFalse(any("example-private" in p or "ops@" in p for p in found), found)


class Range(unittest.TestCase):
    """The commits checked: base..head, or the whole branch when the base is unknown or not an
    ancestor (a force-push, a new branch)."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.cwd = os.getcwd()
        os.chdir(self.tmp.name)
        env = {**os.environ, "GIT_AUTHOR_NAME": "a", "GIT_AUTHOR_EMAIL": "a@example.com",
               "GIT_COMMITTER_NAME": "a", "GIT_COMMITTER_EMAIL": "a@example.com"}
        run = lambda *a: subprocess.run(["git", *a], check=True, capture_output=True, text=True, env=env).stdout.strip()
        run("init", "-q", "-b", "main")
        run("commit", "-q", "--allow-empty", "-m", "one")
        self.one = run("rev-parse", "HEAD")
        run("commit", "-q", "--allow-empty", "-m", "two")
        self.two = run("rev-parse", "HEAD")
        run("checkout", "-q", "--orphan", "other")
        run("commit", "-q", "--allow-empty", "-m", "elsewhere")
        self.other = run("rev-parse", "HEAD")

    def tearDown(self):
        os.chdir(self.cwd)
        self.tmp.cleanup()

    def test_ranges(self):
        self.assertEqual(leakscan.commit_range(self.one, self.two), [self.two])
        self.assertEqual(sorted(leakscan.commit_range("-", self.two)), sorted([self.one, self.two]))
        self.assertEqual(sorted(leakscan.commit_range("0" * 40, self.two)), sorted([self.one, self.two]))  # unknown here
        self.assertEqual(sorted(leakscan.commit_range(self.other, self.two)), sorted([self.one, self.two]))  # not an ancestor

    def test_a_git_failure_is_named(self):
        with self.assertRaises(leakscan.ScanError):
            leakscan.commit_range("-", "0" * 40)

class Exits(unittest.TestCase):
    """The command's exit status: 0 clean, 1 findings, 2 an error, in one line, never a traceback."""

    def run_scan(self, *args, env=None):
        here = os.path.dirname(os.path.abspath(__file__))
        return subprocess.run([sys.executable, "-B", os.path.join(here, "leakscan.py"), *args],
                              capture_output=True, text=True, env={**os.environ, **(env or {})})

    def test_exit_codes(self):
        with tempfile.TemporaryDirectory() as tmp:
            deny, text = os.path.join(tmp, "deny.txt"), os.path.join(tmp, "t.txt")
            with open(deny, "w") as f:
                f.write("example-private.net\n")
            with open(text, "w") as f:
                f.write("plain words\n")
            self.assertEqual(self.run_scan("code", text, env={"DENY_LIST_FILE": deny}).returncode, 0)
            with open(text, "w") as f:
                f.write("see example-private.net\n")
            self.assertEqual(self.run_scan("code", text, env={"DENY_LIST_FILE": deny}).returncode, 1)
            out = self.run_scan("commits", "-", "0" * 40, env={"DENY_LIST_FILE": deny})
            self.assertEqual(out.returncode, 2)
            self.assertNotIn("Traceback", out.stderr)
            self.assertEqual(len(out.stderr.strip().splitlines()), 1)
            for args in (("code", os.path.join(tmp, "missing.txt")), ("commits", "-")):
                out = self.run_scan(*args, env={"DENY_LIST_FILE": deny})
                self.assertEqual(out.returncode, 2, args)
                self.assertNotIn("Traceback", out.stderr)

if __name__ == "__main__":
    unittest.main()
