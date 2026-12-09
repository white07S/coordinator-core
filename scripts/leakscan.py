#!/usr/bin/env python3
"""Checks what goes public from this repository: commit messages, authors, and pull request text.

    leakscan.py commit-msg <file>      the commit-msg hook (.githooks/commit-msg; `just setup`)
    leakscan.py commits <base> <head>  every commit in base..head (base "-": all reachable from head):
                                       its message, author and committer
    leakscan.py text <file>            a pull request's title and body, or any text
    leakscan.py code <file>            the deny-list only (code may name its own agents)
    leakscan.py push <list>            what a push would make public (the runner's pre-push hook):
                                       NUL-separated records "commit <sha>" (as in `commits`),
                                       "name <path or ref>" and "object <sha> <label>" (as in `code`)

Always refused: trailers that credit or link a tool or a session (Co-Authored-By, *-Session,
Signed-off-by, Agent, Generated-by, in the message's trailer block), the names of automated
workers, and a tool (by its name or its domain) as author or committer. Also refused, when a
deny-list is present: the private words a deployment keeps out of public text. The deny-list is
never part of this repository: it is read from the file DENY_LIST_FILE names, else the one the git
setting leakscan.denyList names; with neither, those checks are skipped (a contributor's machine).

Deny-list format, one entry per line: `word:<w>` (a whole word, any case), `cidr:<net>` (an
address in that range), anything else a text (any case); `#` starts a comment. A finding names the
entry's line number, never the private text itself, nor the identity it was found in. Standard library only.
"""

import ipaddress
import os
import re
import subprocess
import sys

TRAILER_KEYS = re.compile(r"(?i)^(co-authored-by|[a-z-]*-session|signed-off-by|agent|generated-by)$")
WORKERS = re.compile(r"(?i)\b(claude|codex)-worker\b|generated with \[?(claude code|codex)|\U0001F916")
TOOL_NAMES = {"claude", "claude code", "codex", "chatgpt", "copilot"}
TOOL_DOMAINS = ("anthropic.com", "openai.com")
IPV4 = re.compile(r"\b(?:\d{1,3}\.){3}\d{1,3}\b")
IPV6 = re.compile(r"(?<![0-9A-Za-z:.])[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){1,7}(?::(?:\d{1,3}\.){3}\d{1,3})?(?![0-9A-Za-z:]|\.\d)")
SCISSORS = "# ------------------------ >8 ------------------------"


class ScanError(Exception):
    pass


def deny_list():
    """The deny-list's entries, or None when there is none: the file DENY_LIST_FILE names, else the
    one the git setting leakscan.denyList names (`git config --global leakscan.denyList <path>`).
    A file named but missing is an error."""
    path = os.environ.get("DENY_LIST_FILE")
    if not path:
        out = subprocess.run(["git", "config", "--get", "leakscan.denyList"], capture_output=True, text=True)
        path = os.path.expanduser(out.stdout.strip()) if out.returncode == 0 else ""
    if not path:
        return None
    if not os.path.isfile(path):
        raise ScanError("the deny-list file named (DENY_LIST_FILE or leakscan.denyList) does not exist")
    entries = []
    with open(path, encoding="utf-8") as f:
        for n, raw in enumerate(f, 1):
            line = raw.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("word:"):
                entries.append((n, "word", re.compile(r"(?<![A-Za-z0-9])" + re.escape(line[5:]) + r"(?![A-Za-z0-9])", re.I)))
            elif line.startswith("cidr:"):
                try:
                    entries.append((n, "cidr", ipaddress.ip_network(line[5:], strict=False)))
                except ValueError:
                    raise ScanError(f"deny-list entry {n} is not an address range") from None
            else:
                entries.append((n, "text", line.lower()))
    return entries


def addresses(text):
    for ip in IPV4.findall(text) + IPV6.findall(text):
        try:
            yield ipaddress.ip_address(ip)
        except ValueError:
            pass


def denied(text, entries):
    found, low = [], text.lower()
    ips = None
    for n, kind, e in entries or []:
        if kind == "word" and e.search(text) or kind == "text" and e in low:
            found.append(f"deny-list entry {n}")
        elif kind == "cidr":
            ips = list(addresses(text)) if ips is None else ips
            if any(ip.version == e.version and ip in e for ip in ips):
                found.append(f"deny-list entry {n}")
    return found


def trailers(msg):
    """The refused keys among the message's trailers, as git itself reads them
    (`git interpret-trailers --parse`: the last paragraph's trailer block, its rules for prose,
    comments and a patch's divider)."""
    out = subprocess.run(["git", "interpret-trailers", "--parse"], input=msg, capture_output=True, text=True)
    if out.returncode != 0:
        raise ScanError("git interpret-trailers failed")
    keys = [line.split(":", 1)[0].strip() for line in out.stdout.splitlines() if ":" in line]
    return [k for k in keys if TRAILER_KEYS.match(k)]


def trailer_name(key):
    """How a refused key is named in a finding: its usual spelling, never the text as written."""
    k = key.lower()
    if k.endswith("-session"):
        return "a *-Session trailer"
    return {"co-authored-by": "Co-Authored-By", "signed-off-by": "Signed-off-by", "agent": "Agent",
            "generated-by": "Generated-by"}[k]


def editor_text(msg):
    """A message as git will store it: without its comment lines and what follows the scissors."""
    msg = msg.split(SCISSORS, 1)[0]
    return "\n".join(l for l in msg.splitlines() if not l.startswith("#"))


def check_message(msg, entries):
    problems = [f"a trailer is not allowed: {trailer_name(k)}" for k in trailers(msg)]
    if WORKERS.search(msg):
        problems.append("names an automated worker or tool credit")
    return problems + denied(msg, entries)


def check_ident(who, ident, entries):
    """ident is 'Name <email>'. A finding never repeats the identity."""
    name, _, email = ident.partition("<")
    email = email.rstrip(">").strip().lower()
    tool = name.strip().lower() in TOOL_NAMES or any(email == d or email.endswith("@" + d) or email.endswith("." + d) for d in TOOL_DOMAINS)
    problems = [f"the {who} is a tool, not a person"] if tool else []
    return problems + [f"{who}: {p}" for p in denied(ident, entries)]


def git(*args):
    out = subprocess.run(["git", *args], capture_output=True, text=True)
    if out.returncode != 0:
        raise ScanError(f"git {args[0]} failed: {out.stderr.strip().splitlines()[-1] if out.stderr.strip() else out.returncode}")
    return out.stdout


def commit_range(base, head):
    """The commits to check: base..head, or every commit reachable from head when base is "-", is
    unknown here, or is not an ancestor of head (a force-push, a new branch)."""
    if base != "-":
        known = subprocess.run(["git", "cat-file", "-e", base + "^{commit}"], capture_output=True).returncode == 0
        if known and subprocess.run(["git", "merge-base", "--is-ancestor", base, head], capture_output=True).returncode == 0:
            return git("rev-list", f"{base}..{head}").split()
        print(f"leakscan: {base[:12]} is not an ancestor of {head[:12]} here (a force-push or a new branch): "
              "checking every commit reachable from the head", file=sys.stderr)
    return git("rev-list", head).split()


def check_commit(sha, entries):
    msg = git("log", "-1", "--format=%B", sha)
    ids = git("log", "-1", "--format=%an <%ae>%n%cn <%ce>", sha).splitlines()
    found = check_message(msg, entries) + check_ident("author", ids[0], entries) + check_ident("committer", ids[1], entries)
    return [f"{sha[:12]}: {p}" for p in found]


def check_push(records, entries):
    """Findings for the records of `push`. One `git cat-file` reads every object."""
    problems, fields = [], records.split("\0")[:-1]
    reader = subprocess.Popen(["git", "--no-replace-objects", "cat-file", "--batch"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    i = 0
    while i < len(fields):
        kind, value = fields[i], fields[i + 1]
        i += 2
        if kind == "commit":
            problems += check_commit(value, entries)
        elif kind == "name":
            problems += [f"{value!r}: {p} in its name" for p in denied(value, entries)]
        elif kind == "object":
            label = fields[i]
            i += 1
            reader.stdin.write(value.encode() + b"\n")
            reader.stdin.flush()
            head = reader.stdout.readline().split()
            if len(head) != 3:
                raise ScanError(f"git cat-file: no object {value[:12]}")
            body = reader.stdout.read(int(head[2]) + 1)[:-1]
            problems += [f"{label!r}: {p}" for p in denied(body.decode(errors="replace"), entries)]
        else:
            raise ScanError("an unknown record")
    reader.stdin.close()
    reader.wait()
    return list(dict.fromkeys(problems))


def main():
    if len(sys.argv) < 3 or sys.argv[1] not in ("commit-msg", "commits", "text", "code", "push") or (sys.argv[1] == "commits" and len(sys.argv) < 4):
        print("\n".join((__doc__ or "").strip().splitlines()[2:9]), file=sys.stderr)
        return 2
    try:
        entries = deny_list()
    except ScanError as e:
        print(f"leakscan: {e}", file=sys.stderr)
        return 2
    problems = []
    try:
        if sys.argv[1] == "commit-msg":
            with open(sys.argv[2], encoding="utf-8") as f:
                problems = check_message(editor_text(f.read()), entries)
            for who, var in (("author", "GIT_AUTHOR_IDENT"), ("committer", "GIT_COMMITTER_IDENT")):
                ident = git("var", var).rsplit(">", 1)[0] + ">"
                problems += check_ident(who, ident, entries)
        elif sys.argv[1] == "commits":
            base, head = sys.argv[2], sys.argv[3]
            for sha in commit_range(base, head):
                problems += check_commit(sha, entries)
        elif sys.argv[1] == "push":
            with open(sys.argv[2], encoding="utf-8", errors="replace", newline="") as f:
                problems = check_push(f.read(), entries)
        else:
            with open(sys.argv[2], encoding="utf-8", errors="replace") as f:
                text = f.read()
            problems = denied(text, entries)
            if sys.argv[1] == "text" and WORKERS.search(text):
                problems.append("names an automated worker or tool credit")
    except (ScanError, OSError) as e:
        print(f"leakscan: {e}", file=sys.stderr)
        return 2
    if entries is None:
        print("leakscan: no deny-list here; only the trailer and author checks ran", file=sys.stderr)
    for p in problems:
        print(f"leakscan: {p}", file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
