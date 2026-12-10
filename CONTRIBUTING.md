# Contributing

Thank you for helping. Issues and pull requests are welcome.

## Build and test

You need Go (the version in `go.mod`), Node.js 20 with npm (for the status page), Python 3 (for
the scripts) and Postgres 16 or later for the database tests.

    just setup      # once: installs the commit-msg hook
    just check      # gofmt, go vet, the tests with the race detector, the scripts' tests
    just tracked-files  # no build output or very large file is tracked
    just web-check  # the committed status page is its sources' build
    just build      # the program, in bin/

The database tests need three roles on a test database (owner, app, read-only); `.github/ci/init.sql`
creates them, and `TEST_DATABASE_URL`, `TEST_DATABASE_URL_MIGRATIONS` and
`TEST_DATABASE_URL_READONLY` point the tests at them. Without them those tests are skipped.

The status page is in `web/` (Vite, React, TypeScript, Tailwind). The built page in `web/dist` is
committed, because the program embeds it: after changing `web/`, run `just web` and commit
`web/dist` with the change (`just web-check` says whether they match). CI fails when they differ.

CI also fails, on pull requests and on `main`, when git tracks build output (anything inside a
folder named `target*` or `node_modules`, or an `*.o`, `*.rlib` or `*.rmeta` file) or a file
larger than 5 MB, and names each path.

## Proposing a change

- Open an issue first for anything larger than a fix, using the issue form: the problem, the
  proposal, and when it is done.
- One change per pull request, with tests. Fill in the pull request template.
- A deployment-specific need becomes a general option or extension point (configuration, an
  interface), with a neutral default.
- A new or changed option gets its row in the README's configuration reference (type, default or
  "required", meaning, example) and, where it applies, a place in `examples/`. CI checks that
  the reference names every option of the schema and no other (not the cells' content: review
  those), and loads the three example files.
- Tests, examples and fixtures use made-up values (`example.com`, `acme/shop`, `127.0.0.1`).

## Commit messages

    <area>: <what changed, imperative, at most 72 characters>

    <optional: one to three short lines on why, for a user of the project>

For example `outbox: retry a lost delivery with backoff`. No trailers (`Co-Authored-By`,
`Signed-off-by` and the like); the commit hook installed by `just setup` checks this. A maintainer
who keeps a list of words that must never appear in public text points the hook at it with
`git config --global leakscan.denyList <file>` (format: `scripts/leakscan.py`).

## Releasing

For maintainers. The release workflow is the only thing that publishes a GitHub release: do not
create one by hand.

1. On `main`, through a pull request: put the changes listed under `## Unreleased` in
   `CHANGELOG.md` under a new heading `## vX.Y.Z`.
2. Tag the merged commit and push the tag:

       git tag vX.Y.Z <commit>
       git push origin vX.Y.Z

3. The workflow (`.github/workflows/release.yml`) runs CI and the leak checks on the tag, then
   publishes the release with that section as its notes. A tag without a section fails. If the
   release already exists, the run succeeds when its notes are the same and fails, naming the
   first differing line, when they are not.

By contributing you agree that your contribution is licensed under the Apache License 2.0.
