#!/usr/bin/env python3
"""Publishes the GitHub release of a tag, with the tag's CHANGELOG.md section as its notes.

When the tag already has a release, its notes are only compared with that section: it is never
edited or deleted. Needs gh with a token (GH_TOKEN) and the tag in TAG or as the argument.
Standard library only.
"""

import itertools
import json
import os
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


class Failure(Exception):
    pass


def section(changelog, tag):
    """The lines under "## <tag>", up to the next "## " heading; "" without such a section."""
    after = itertools.dropwhile(lambda line: line != f"## {tag}", changelog.split("\n"))
    next(after, None)
    return "\n".join(itertools.takewhile(lambda line: not line.startswith("## "), after)).strip("\n")


def gh(*args, **kwargs):
    return subprocess.run(["gh", *args], capture_output=True, text=True, encoding="utf-8", **kwargs)


def published_notes(tag, root):
    """The notes of the tag's release, or None when it has none."""
    view = gh("release", "view", tag, "--json", "body", cwd=root)
    if view.returncode == 0:
        return json.loads(view.stdout)["body"]
    if view.stderr.strip() == "release not found":
        return None
    raise Failure(f"cannot tell whether {tag} has a release: {view.stderr.strip()}")


def first_difference(notes, published):
    """Names the first line in which they differ, or None. Line endings and outer blank lines do not count."""
    ours, theirs = (text.replace("\r\n", "\n").strip("\n").split("\n") for text in (notes, published))
    for number, (our, their) in enumerate(itertools.zip_longest(ours, theirs), 1):
        if our != their:
            ours_, theirs_ = ("no such line" if line is None else repr(line) for line in (our, their))
            return f"line {number}: CHANGELOG.md has {ours_}, the release has {theirs_}"
    return None


def publish(tag, root):
    with open(os.path.join(root, "CHANGELOG.md"), encoding="utf-8") as f:
        notes = section(f.read(), tag)
    if not notes.strip():
        raise Failure(f"CHANGELOG.md has no section '## {tag}'")
    published = published_notes(tag, root)
    if published is not None:
        difference = first_difference(notes, published)
        if difference:
            raise Failure(f"the release {tag} already exists with other notes; first difference at {difference}")
        return f"the release {tag} already exists with these notes; nothing to do"
    created = gh("release", "create", tag, "--title", tag, "--notes-file", "-", "--verify-tag",
                 cwd=root, input=notes + "\n")
    if created.returncode != 0:
        raise Failure(f"gh release create failed: {created.stderr.strip()}")
    return f"published the release {tag}"


def main(argv, root=ROOT):
    tag = argv[0] if argv else os.environ.get("TAG", "")
    if not tag:
        print("no tag: set TAG or pass it as the argument", file=sys.stderr)
        return 2
    try:
        print(publish(tag, root))
    except Failure as failure:
        print(failure, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
