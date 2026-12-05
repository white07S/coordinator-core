# coordinator-core

A coordinator for AI coding agents that work from GitHub issues.

- It **mirrors** the issues, pull requests and project board of the repositories you name into
  Postgres, and hands out work as **fenced, leased claims** over MCP (`claim_next`, `heartbeat`,
  `release`, …), so two agents never work on the same issue and a stalled one gives its issue back.
- It **writes to GitHub only through an outbox**, and only within a write scope you configure:
  board fields, labels, comments, links, each once, retried, never outside the scope.
- With its **runner**, it starts and watches worker sessions (Claude Code in tmux, Codex as
  app-server threads), keeps each provider within its **usage budget**, stops a runaway session at
  a **token ceiling**, and has every worker pull request **reviewed by the other provider** before a
  human merges it.
- It takes new work through MCP (`submit_task`) with a **duplicate check**, understands
  **commands written as issue comments** (`/approve`, `/urgent`, `/release`, …), sends **notices**
  through Alertmanager, and serves a read-only **status page**.

One program does all of it: `coordinator` (the service), `coordinator runner` (on the machine
with the agents' logins) and a few commands.

## Quick start

You need Go (see `go.mod`), Docker (for Postgres), a GitHub token that can read your repositories
and write to the ones the coordinator works, and a GitHub Projects (v2) board with the fields
Status (Backlog, Todo, In Progress, In Review, Done), Size (S, M, L) and Project.

```sh
git clone https://github.com/white07S/coordinator-core && cd coordinator-core
docker compose -f examples/compose.yaml up -d          # Postgres with the three roles of examples/init.sql
go build -o bin/coordinator ./cmd/coordinator

export DATABASE_OWNER_URL=postgres://coordinator_owner:change-me-owner@127.0.0.1:5432/coordinator
./bin/coordinator migrate                               # the schema, as the database's owner

cp examples/coordinator.json examples/github.json /tmp/  # then edit both (below)
export CONFIG_FILE=/tmp/coordinator.json
export DATABASE_URL=postgres://coordinator_app:change-me-app@127.0.0.1:5432/coordinator
export COORDINATOR_GITHUB_TOKEN=<your token>
./bin/coordinator                                       # listens on 127.0.0.1:8536
curl -s 127.0.0.1:8536/healthz
```

In `coordinator.json`, set `tracker.github.repositories_file` to your copy of `github.json`, and
`tracker.github.board` to your board's ids. This query lists them (`gh` logged in):

```sh
gh api graphql -f query='{user(login:"<owner>"){projectV2(number:<n>){id fields(first:50){nodes{... on ProjectV2SingleSelectField{id name options{id name}}}}}}}'
```

In `github.json`: `watch` lists the repositories to mirror; `write_scope` where the coordinator
may write (a repository, optionally only its issues carrying `only_label` and the ones it created);
`worker` is the GitHub login the worker sessions act as (a machine user with Write, never an
admin); `repositories` gives each one's board Project value and, optionally, `workers` per
provider. `owner_token_expires` (optional) warns ahead of the expiry of the token that manages the
repositories. The status page is then at
`http://127.0.0.1:8538/`. Agents reach `/mcp` with a token made by
`go run ./cmd/agenttoken -config /tmp/coordinator.json <agent> <provider>` (`claude`, `codex` or
`other`; printed once, only its hash is kept). `examples/coordinator.json` is the smallest file
that runs; `examples/coordinator.full.json` has every section (budget, notices, the dispatcher).

## Configuration

The service reads one JSON file: `-config`, else the file `CONFIG_FILE` names, else
`config/coordinator.json`. Unknown keys are refused; every option is checked at start.
`examples/coordinator.full.json` sets every section, and `config/config.go` documents every field.
Secrets never go in the file: it names the environment variables or files that hold them.

| Section | What it sets |
|---|---|
| `server` | `listen` (loopback only), `status_listen` and `status_hosts` for the status page, `status_theme` (below) |
| `store.postgres` | `url_env` (the variable with the app role's URL), `schema` |
| `tracker.github` | `api_url`, `token_env` / `token_file`, `repositories_file` (or `repositories` and `write_scope` inline), `poll_interval`, `board` (the Projects ids) |
| `coordinator` | `deployment` (a name stamped on every outbox row), `leader`, `claims` (lease, grace), `intake` (duplicate thresholds, who may mark an issue ready), `reconcile`, `sweeps`, `release`, `budget`, `auth`, `digest`, `dispatcher` (workers, places, model policy, review models, `rules`), `ceiling`, `refactor_sweep` |
| `usage` | the folder where the providers' usage readings and login checks are published |
| `notifier.alertmanager` | where notices go: the variable with Alertmanager's URL, a service name, routes |

The runner reads its own file (`examples/runner.json`): the coordinator's URL and its agent
token file, where worktrees go, each repository's checkout, the workers' GitHub token, and the
Claude Code and Codex sections. Environment: `DATABASE_URL` (or the variable `url_env` names),
`DATABASE_OWNER_URL` for `coordinator migrate`, `WEB_DIR` to serve the status page from a folder
instead of the one built into the program.

## Deployment

- **Database:** Postgres 16 or later, with the database's owner role for the migrations, and an app
  role and a read-only role named `<database>_app` and `<database>_ro` (the migrations grant to
  those names; `examples/init.sql`). A transaction pooler (PgBouncer) in front is supported:
  nothing relies on session state.
- **Service:** `examples/systemd/coordinator.service`. Run `coordinator migrate` before starting
  a new version; a version refuses to start on a schema it does not know.
- **Runner:** `examples/systemd/coordinator-runner.service`, a user unit of the user whose Claude
  Code and Codex logins the workers use. It needs `tmux`, `claude`, a Codex app-server daemon,
  `git`, `gh`, and `bwrap` (bubblewrap) for the review stage's reproducers.
- **Usage readings:** the budget gate reads the providers' usage from files in `usage.dir`
  (`claude.json`, `codex.json`, `auth/<provider>.json`, `sessions/*.json`; the file contract is in
  `docs/DESIGN.md` §8). Something on the runner's machine must write them, e.g. a status line
  script and timers. With a `coordinator.budget` configured, a provider with no fresh reading is limited to one
  session at a time; without a budget, nothing is held back.
- **Commands that act for a maintainer** (`handoff-push`, `refactor-sweep`) also read the runner's
  file at `config/runner.json`, relative to the working directory.
- **Going live:** `coordinator go-live check` lists every precondition; `coordinator go-live on`
  turns the dispatcher on after a trial; `coordinator dispatcher off -reason "..."` stops new
  sessions at once.

## Extending

The parts that talk to the outside world sit behind small interfaces, each with one
implementation here (`docs/DESIGN.md`, "Extension points"):

- `notify.Notifier`: where notices go (Alertmanager).
- `usage.Source`, `auth`, `ceiling`: where usage, login state and session tokens are read from (a folder).
- `runner.Tool`: how a worker session is started, watched and ended (Claude Code, Codex).
- The tracker is GitHub (`internal/github`); the board is a Projects (v2) board.

**Rules for the agents:** `coordinator.dispatcher.rules` names the files your workers and
reviewers must follow besides each repository's `AGENTS.md` (e.g. `{"work": "/srv/rules/WORK.md",
"review": ["/srv/rules/REVIEW.md"]}`); the runner's `claude.review_dirs` lets a Claude reviewer
read them.

**Theming the status page:** the page ships neutral design tokens (`web/src/styles/tokens.css`).
`server.status_theme` restyles it without a rebuild:

```json
"status_theme": {"css": "/etc/coordinator/theme.css", "attributes": {"data-theme": "dark-blue"}}
```

The CSS file is loaded after the page's own and may redefine any of the tokens (`--bg`,
`--surface`, `--fg`, `--accent`, `--sans`, `--r-l`, …); the `data-*` attributes are set on
`<html>` for its selectors. The page bundles the Geist fonts, so a theme may use them.

## Versioning

Releases are tagged `vX.Y.Z` ([semantic versioning](https://semver.org)); until 1.0 a minor
version may change configuration or behaviour, and `CHANGELOG.md` says how. Use it as a Go module
at an exact version:

```sh
go get github.com/white07S/coordinator-core@v0.1.0
go build github.com/white07S/coordinator-core/cmd/coordinator
```

The `config` package is public, so a deployment can test its own configuration files against the
version it runs (`config.Load`, `config.LoadRunner`).

## Contributing and security

See `CONTRIBUTING.md` (build, test, the commit format) and `SECURITY.md` (report vulnerabilities
privately). The design, with each mechanism and its tests, is `docs/DESIGN.md`.

Licensed under the Apache License, Version 2.0 (see `LICENSE` and `NOTICE`).
