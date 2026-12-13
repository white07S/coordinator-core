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

You need Go (see `go.mod`), Docker (for Postgres), and on GitHub:

- a Projects (v2) board **owned by a user account** (an organisation's board is not supported
  yet) with the single-select fields Status (Backlog, Todo, In Progress, In Review, Done), Size
  (S, M, L) and Project;
- for the coordinator, a classic personal access token of the board's owner with the scopes
  `repo` and `project` (it reads and writes issues, labels, comments and the board; a
  fine-grained token cannot reach a user's board);
- for the workers, later, a machine user with Write on the repositories (see
  [Logins and credentials](docs/guides/logins-and-credentials.md)).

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
`tracker.github.board` to your board's ids. This query lists them (`gh` logged in, with the
`read:project` scope: `gh auth refresh -s read:project`):

```sh
gh api graphql -f query='{user(login:"<owner>"){projectV2(number:<n>){id fields(first:50){nodes{... on ProjectV2SingleSelectField{id name options{id name}}}}}}}'
```

Its `id` is `board.project_id`; the field named Status gives `board.status.id` and, from its
options, `board.status.options` (each option's name → its id); Size and Project likewise give
`board.size` and `board.project`. `board.login` and `board.number` are the `<owner>` and `<n>` you
asked with.

`/healthz` answers as soon as the service runs, even when every GitHub call fails: check the log
(`mirror rebuild failed … 401` means a bad token) and the status page's "Last sync" card, which
shows each repository's mirror and when it was last polled. Until the mirror is built, nothing
else runs: no claims, no budget readings, no notices.

In `github.json`: `watch` lists the repositories to mirror; `write_scope` where the coordinator
may write (a repository, optionally only its issues carrying `only_label` and the ones it created);
`worker` is the GitHub login the worker sessions act as (a machine user with Write, never an
admin); `repositories` gives each one's board Project value and, optionally, `workers` and
`reviewers` per provider. `owner_token_expires` (optional) warns ahead of the expiry of the token that manages the
repositories. The status page is then at
`http://127.0.0.1:8538/` (its data, as JSON: `/api/status` there). The guides write
`coordinator`: the binary you built, on your `PATH` or by its path. Agents reach `/mcp` with a token made by
`go run ./cmd/agenttoken -config /tmp/coordinator.json <agent> <provider>` (`claude`, `codex` or
`other`; printed once, only its hash is kept). `examples/coordinator.json` is the smallest file
that runs; `examples/coordinator.full.json` has every section (budget, notices, the dispatcher).

## How it works

An issue's life, with the parts that move it:

```
 intake            board             dispatcher             worker session
 Task form   ─▶  Backlog ─▶ Todo  ─▶  claim (fenced,    ─▶  in its own worktree,
 submit_task     (ready, grace,       leased) for a         branch, pull request
 duplicate check  blockers)           worker agent
                                                                  │
   Done  ◀─  maintainer merges  ◀─  merge gate  ◀─  review by the other provider
             (an admin; never      (green checks,   (blocking findings with proof;
              a worker)             clean review)    fix rounds, disputes, limits)
```

**The mirror and the outbox.** The coordinator reads the issues, pull requests and board of
the repositories you name into Postgres, and writes to GitHub only through an outbox: each
label, Status, comment or link once, retried, and never outside the write scope you configure.
See [docs/DESIGN.md](docs/DESIGN.md) for how.

**Picking up work.** Issues enter through the Task form or `submit_task` (with a duplicate
check), wait in Backlog until a maintainer marks them ready, and are handed out from Todo after a
grace period, never while blocked or meant for a human. → [Picking up work](docs/guides/picking-up-work.md)

**Claims and sessions.** A claim is fenced and leased: one agent per issue, and a stalled one
gives its issue back. With the dispatcher on, the runner starts a worker session per claim, in
its own worktree, as a GitHub machine user that can push and open pull requests but cannot merge.
→ [Logins and credentials](docs/guides/logins-and-credentials.md)

**Budget.** Sessions start only within each provider's usage limits (routine and urgent work have
their own), within places per repository and a machine cap, and a session that passes its token
ceiling is wrapped up. → [Budget and sessions](docs/guides/budget-and-sessions.md)

**Review.** Every worker pull request is reviewed by the other provider, read-only, from the
issue's spec and the diff. Blocking findings need proof; the worker fixes or disputes them, and
a dispute is settled by a reproducer or one arbiter. A maintainer merges only after the merge
gate passes. → [The review stage](docs/guides/review-stage.md),
[Disagreements and loops](docs/guides/disagreements-and-loops.md)

**When a pull request needs the worker again.** Requested changes, a conflict with the base, or
checks that fail after the worker ended bring the same worker back to its branch; a change to
`.github/workflows` is handed to a maintainer. → [Hand-offs, conflicts and failed
checks](docs/guides/handoffs-conflicts-checks.md)

**Talking to it.** Maintainers steer with comments on issues and pull requests (`/ready`,
`/assign`, `/release`, `/review`, …), and the coordinator sends notices for what needs a person.
→ [Commands and notices](docs/guides/commands-and-notices.md)

**Running it.** → [Operations](docs/guides/operations.md) (deploy, upgrade, back up, go live,
turn off, recover) and [Security model](docs/guides/security-model.md) (what isolates sessions,
and the known limits).

## Configuration

The service reads one JSON file: `-config`, else the file `CONFIG_FILE` names, else
`config/coordinator.json` (`coordinator go-live` and `coordinator dispatcher` read the deployed
file instead: `-config`, default `/etc/coordinator/coordinator.json`). Unknown keys are refused, and the options are checked at start: a
missing required option, a bad value or a contradiction stops the program with a message naming
the key.
Secrets never go in the file; it names the environment variable or the file that holds each.
`examples/coordinator.json` is the smallest file that runs; `examples/coordinator.full.json` sets
every section. CI loads both, and `examples/runner.json`, and checks that the reference below
names every option and no other.

A section marked *optional* turns its feature off when left out. A duration is written like
`"45s"`, `"10m"` or `"2h"`; a duration left out (or `"0s"`) takes its default, and a negative one
is refused. `<provider>` is `claude` or `codex`; `[]` is an entry of a list.

### The service's file

| Option | Type | Default | Meaning | Example |
|---|---|---|---|---|
| `server.listen` | address | required | where MCP agents, the runner and `/healthz` are served; loopback only | `"127.0.0.1:8536"` |
| `server.status_listen` | address | off | the status page's own listener; loopback only, another port | `"127.0.0.1:8538"` |
| `server.status_hosts` | list of hostnames | none; needs `status_listen` | names the status page answers besides loopback (a reverse proxy's) | `["status.example.com"]` |
| `server.status_theme.css` | absolute path | required with `status_theme` (optional section; needs `status_listen`) | CSS loaded after the page's own: it may redefine any design token | `"/etc/coordinator/theme.css"` |
| `server.status_theme.attributes` | map of `data-*` attributes | none | set on `<html>` for the theme's selectors | `{"data-theme": "blue"}` |
| `store.postgres.url_env` | variable name | required | the environment variable holding the app role's connection URL | `"DATABASE_URL"` |
| `store.postgres.schema` | name | `public` | the schema holding this deployment's tables | `"coordinator"` |
| `tracker.github.api_url` | URL | `https://api.github.com` | GitHub's REST and GraphQL API | `"https://api.github.com"` |
| `tracker.github.token_env` | variable name | one of these two | the variable holding the coordinator's GitHub token, read first | `"COORDINATOR_GITHUB_TOKEN"` |
| `tracker.github.token_file` | path | one of these two | the file holding the token, when the variable is unset | `"~/.config/coordinator/github-token"` |
| `tracker.github.repositories_file` | path | this, or the two lists below | the repositories file: `watch`, `write_scope`, `worker`, each repository's Project, `workers` and `reviewers` (shape: `examples/github.json`) | `"/etc/coordinator/github.json"` |
| `repositories.<key>.land` (repositories file) | `off`, `merge` or `fast-forward` | `off` | how a worker's pull request is landed once the merge gate passes; needs `full_name` of a watched repository and `notifier.alertmanager` (see "Landing" in `docs/DESIGN.md`) | `"fast-forward"` |
| `repositories.<key>.merge_base` (repositories file) | boolean | `false` | [merge the base into a cleanly reviewed branch](docs/guides/handoffs-conflicts-checks.md#conflicts-with-the-base) when it falls behind, even with landing off. Enable for a watched repository you fast-forward yourself | `true` |
| `repositories.<key>.identity` (repositories file) | {`name`, `email`} | required with `fast-forward`; a `public` repository defaults to `public_identity` | the identity a fast-forwarded pull request's commits must carry | `{"name": "acme", "email": "1+acme@users.noreply.github.com"}` |
| `tracker.github.repositories` | list of `owner/name` | without a repositories file: required | the repositories to mirror | `["acme/shop"]` |
| `tracker.github.write_scope[].repository` | `owner/name` | without a repositories file: required (may be empty) | a watched repository the coordinator may write to | `"acme/shop"` |
| `tracker.github.write_scope[].only_label` | label | none | write only to issues with this label, those it created, and their claims' pull requests | `"automation"` |
| `tracker.github.workers` | map of `owner/name` → {provider: count} | 2 per provider | worker sessions at once per repository and provider (`claude` or `codex`, 0 to 8; checked when the dispatcher is used) | `{"acme/shop": {"claude": 2, "codex": 1}}` |
| `tracker.github.weights` | map repository → integer | `1` per repository | relative share of machine places; positive integers, read from each repositories-file entry's `weight` (or set here without that file); idle shares are available to other repositories; fractional shares carry forward to avoid rounding bias and starvation | `{"acme/shop": 2}` |
| `tracker.github.reviewers` | map of `owner/name` → {provider: count} | 1 per provider | review and arbiter sessions at once per repository and provider, apart from `workers` (`claude` or `codex`, 0 to 8; 0 stops that provider's reviews there; checked when the dispatcher is used) | `{"acme/shop": {"claude": 1, "codex": 1}}` |
| `tracker.github.public` | list of `owner/name` | none; with a repositories file, its repositories' `public: true` | public repositories: their sessions are told everything they write there is public, and commit as `public_identity` with no tool attribution; each must be watched | `["acme/lib"]` |
| `tracker.github.public_identity.name` | name | required with `public`; with a repositories file, its `public_identity` | the git author and committer name in a public repository | `"acme"` |
| `tracker.github.public_identity.email` | email address | required with `public` | the git author and committer address in a public repository (e.g. a GitHub noreply address) | `"1+acme@users.noreply.github.com"` |
| `tracker.github.public_owner_label` | label | `owner:agent` | the owner label a claim puts on its issue in a public repository, in place of `owner:<agent>`; must start with `owner:` and be no worker agent's own label; without an open claim it counts as no owner (`/assign` still uses `owner:<agent>`) | `"owner:bot"` |
| `tracker.github.poll_interval` | duration | `45s` | how often each repository is polled | `"45s"` |
| `tracker.github.board.login` | login | required | the Projects (v2) board's owner | `"acme"` |
| `tracker.github.board.number` | integer | required | the board's number | `7` |
| `tracker.github.board.project_id` | node id | required | the board's node id | `"PVT_example0001"` |
| `tracker.github.board.status.id` | node id | required | the Status field | `"PVTSSF_example0001status"` |
| `tracker.github.board.status.options` | map name → option id | required | Backlog, Todo, In Progress, In Review, Done | `{"Todo": "aaaa0002"}` |
| `tracker.github.board.size.id` | node id | required | the Size field | `"PVTSSF_example0001size"` |
| `tracker.github.board.size.options` | map name → option id | required | S, M, L | `{"S": "bbbb0001"}` |
| `tracker.github.board.project.id` | node id | required | the Project field | `"PVTSSF_example0001project"` |
| `tracker.github.board.project.options` | map name → option id | required | the field's values | `{"Shop": "cccc0001"}` |
| `tracker.github.board.project_name` | name | required | the Project value for a repository the repositories file gives none | `"Shop"` |
| `coordinator.deployment` | name | required | this running coordinator; its outbox rows carry it, and it sends no other deployment's | `"main"` |
| `coordinator.leader.name` | name | required | the leader lease's name, shared by the instances of one deployment | `"main"` |
| `coordinator.leader.ttl` | duration | required | how long the lease holds without renewal | `"30s"` |
| `coordinator.leader.renew` | duration | required | how often the leader renews it; at most half of `ttl` | `"10s"` |
| `coordinator.claims.lease` | duration | `15m` | how long a claim lives without a heartbeat | `"15m"` |
| `coordinator.claims.grace` | duration | `30m` | how long an unassigned issue in Todo waits before any agent may take it | `"30m"` |
| `coordinator.intake.wait` | duration | `2s` | how long `submit_task` waits for its issue number before answering "pending" | `"2s"` |
| `coordinator.intake.blocker_timeout` | duration | `24h` | how long a "Blocked by" naming a pending task may stay unresolved | `"24h"` |
| `coordinator.intake.duplicates.refuse` | 0 to 1 | `0.8` (the three together: give all or none) | similarity at which a new task is refused as a duplicate; `0 < floor ≤ flag ≤ refuse ≤ 1` | `0.85` |
| `coordinator.intake.duplicates.flag` | 0 to 1 | `0.5` (with the other two) | similarity at which it is labelled `possible-duplicate` | `0.55` |
| `coordinator.intake.duplicates.floor` | 0 to 1 | `0.3` (with the other two) | similarity below which nothing is compared further | `0.25` |
| `coordinator.intake.ready_agents` | list of agents | nobody | agents that may pass `submit_task`'s `ready` (the owner's approval for Todo) | `["maintainer"]` |
| `coordinator.reconcile.interval` | duration | `1m` | how often GitHub is compared with what the coordinator wrote | `"45s"` |
| `coordinator.reconcile.settle` | duration | `10m` | how long a difference may last before it is repaired | `"5m"` |
| `coordinator.reconcile.lookback` | duration | `168h` | how long fields of closed claims are still checked | `"72h"` |
| `coordinator.sweeps.interval` | duration | `1m` | how often the mirror's sweeps run (blocked, templates, closures) | `"45s"` |
| `coordinator.release.interval` | duration | `1m` | how often expired and stalled claims are released | `"45s"` |
| `coordinator.release.stall_after` | duration | `24h` | a working claim with no progress this long is released | `"12h"` |
| `coordinator.budget.stale_after` | duration | required with `budget` (optional section) | a usage reading older than this is unknown | `"20m"` |
| `coordinator.budget.providers.<provider>.windows` | list: `5h`, `weekly` | required | the usage windows that must be known for this provider | `["5h", "weekly"]` |
| `coordinator.budget.providers.<provider>.routine` | percent | required | routine work stops at this share of a window | `75` |
| `coordinator.budget.providers.<provider>.urgent` | percent | required | urgent work stops at this share; at least `routine` | `95` |
| `coordinator.budget.providers.<provider>.warn_unknown_after` | duration | none | a notice when no window has had a reading for this long | `"2h"` |
| `coordinator.budget.providers.<provider>.orchestration.warn` | percent | none | reserved for the coordinator's own model use: checked when `stop` is set (`routine ≤ warn ≤ stop ≤ 100`), not used yet | `75` |
| `coordinator.budget.providers.<provider>.orchestration.stop` | percent | none | reserved, as `warn` | `85` |
| `coordinator.auth.warn_before` | duration | required with `auth` (optional section) | a login's expiry is announced this long ahead | `"120h"` |
| `coordinator.auth.stale_after` | duration | required with `auth` | a login check older than this is unknown | `"45m"` |
| `coordinator.dispatcher.enabled` | boolean | `false` | start and end worker sessions; needs `workers`. The go-live switch (`coordinator go-live on`, `coordinator dispatcher off`) must also be on for work; reviews start whatever the switch. `coordinator dispatcher hold` keeps back both until `go-live on` | `true` |
| `coordinator.dispatcher.runner` | agent | required with `enabled` or `workers` | the runner's agent: the only token the runner's API accepts | `"runner"` |
| `coordinator.dispatcher.workers.<provider>.agent` | agent | required in an entry (`<provider>`: `claude` or `codex`) | the worker agent the dispatcher claims work for | `"claude-worker"` |
| `coordinator.dispatcher.max_sessions` | integer | `6` | dispatcher sessions at once on the machine, reviewers included (0 to 16; 0 is the default; checked when the dispatcher is used) | `4` |
| `coordinator.dispatcher.models[].provider` | provider | required in a rule | which provider the rule is for | `"claude"` |
| `coordinator.dispatcher.models[].type` | issue type | any | matches the issue's Type | `"bug"` |
| `coordinator.dispatcher.models[].size` | `S`, `M`, `L` | any | matches the issue's Size | `"L"` |
| `coordinator.dispatcher.models[].model` | model name | required in a rule | the model a matching worker runs on, one of its provider's (claude: `opus`, `sonnet`, `haiku`, `fable` or `claude-…`; codex: `gpt-…`, `o<n>…` or `codex-…`); `default` is the tool's own | `"sonnet"` |
| `coordinator.dispatcher.models[].effort` | effort | the tool's | the reasoning effort | `"medium"` |
| `coordinator.dispatcher.review_models[].provider` | provider | required in a rule | as in `models`, for reviews and arbitrations | `"claude"` |
| `coordinator.dispatcher.review_models[].type` | issue type | any (must be empty) | a review's model does not depend on the issue | |
| `coordinator.dispatcher.review_models[].size` | `S`, `M`, `L` | any (must be empty) | as above | |
| `coordinator.dispatcher.review_models[].model` | model name | required in a rule | the model reviews run on; without `review_models`, the work's policy | `"sonnet"` |
| `coordinator.dispatcher.review_models[].effort` | effort | the tool's | the reasoning effort of reviews | `"high"` |
| `coordinator.dispatcher.rules.work` | text | none | the rules a worker's prompt names besides the repository's AGENTS.md (a file, and the part that applies) | `"/etc/coordinator/rules/WORK.md"` |
| `coordinator.dispatcher.rules.review` | list of files | none | the rules a reviewer's and an arbiter's prompt name besides AGENTS.md | `["/etc/coordinator/rules/REVIEW.md"]` |
| `coordinator.dispatcher.rules.public` | text | none | the rules for writing in a public repository, named to its workers and reviewers | `"/etc/coordinator/rules/PUBLIC.md"` |
| `coordinator.dispatcher.interval` | duration | `30s` | how often the dispatcher decides | `"30s"` |
| `coordinator.dispatcher.idle_notice` | duration | `30m` | a notice for a worker session idle without a pull request or in a fix round, or waiting on background work after its turn, for this long | `"30m"` |
| `coordinator.dispatcher.end_after` | duration | `5m` | a session idle this long with its pull request open is ended; a fix round whose turn ended this long ago is judged | `"5m"` |
| `coordinator.digest.at` | `HH:MM` (UTC) | required with `digest` (optional section; needs `notifier.alertmanager`) | when the daily summary is sent, on the route `digest` | `"06:30"` |
| `coordinator.ceiling.tokens` | map size → tokens | none | a claim's sessions are told to wrap up at this many weighted tokens, by the issue's Size (`S`, `M`, `L`) | `{"S": 4000000, "M": 8000000, "L": 16000000}` |
| `coordinator.ceiling.default` | tokens | required with `ceiling` (optional section) | the ceiling of an issue whose size has no entry in `tokens` | `8000000` |
| `coordinator.ceiling.grace` | duration | required with `ceiling` | how long after "wrap up" the claim is stopped | `"15m"` |
| `coordinator.ceiling.hard` | multiple, at least 1 | required with `ceiling` | stopped at once at this multiple of the ceiling | `1.5` |
| `coordinator.refactor_sweep.enabled` | boolean | `false` | `coordinator refactor-sweep` files issues; off, it refuses (`coordinator refactor-sweep dry-run` only shows what it would file) | `false` |
| `coordinator.refactor_sweep.per_week` | integer | `3` | at most this many issues per repository in seven days | `3` |
| `coordinator.refactor_sweep.max_lines` | integer | `80` | a function longer than this is a finding | `100` |
| `usage.dir` | absolute path | required with `budget`, `ceiling` or `auth` | the folder of usage readings and login checks (`docs/DESIGN.md` §8) | `"/var/lib/coordinator/usage"` |
| `usage.poll` | duration | `1m` | how often the folder is read | `"60s"` |
| `notifier.alertmanager.url_env` | variable name | required with `notifier` (optional section) | the variable holding Alertmanager's alerts API URL | `"NOTIFY_URL"` |
| `notifier.alertmanager.service` | name | required with `notifier` | the `service` label on every notice | `"coordinator"` |
| `notifier.alertmanager.routes` | map kind → route | `budget` and `dispatch` required; `auth` with `auth`; `digest` with `digest` | the `route` label for each kind of notice | `{"budget": "limits", "auth": "logins", "dispatch": "workers", "digest": "daily"}` |

### The runner's file

`coordinator runner -config <file>` (default `config/runner.json`; example: `examples/runner.json`).
A path may start with `~/`, the runner's home.

| Option | Type | Default | Meaning | Example |
|---|---|---|---|---|
| `url` | URL | required | the coordinator's address on this machine: `http://127.0.0.1:…` or `http://localhost:…` | `"http://127.0.0.1:8536"` |
| `token_file` | absolute path or `~/` | required | the runner agent's MCP token | `"~/.config/coordinator/runner-token"` |
| `worktrees` | absolute path | required | where worker and review worktrees are made | `"~/.cache/worktrees"` |
| `state_dir` | absolute path | required | the runner's own state | `"~/.cache/coordinator-runner"` |
| `checkouts` | map `owner/name` → absolute path or `~/` | required | each written repository's checkout, from which worktrees are made | `{"acme/shop": "~/src/shop"}` |
| `interval` | duration | `15s` | how often the runner syncs | `"15s"` |
| `github_token_file` | absolute path or `~/` | required | the workers' GitHub token (the machine user's: push and pull requests only) | `"~/.config/coordinator/worker-github-token"` |
| `claude.command` | command | required with `claude` (optional section) | Claude Code | `"claude"` |
| `claude.tmux` | command | required with `claude` | tmux | `"tmux"` |
| `claude.tmux_socket` | name | tmux's default | the workers' own tmux server (`tmux -L`) | `"agents"` |
| `claude.mcp_token_file` | path | required with `claude` | the Claude worker agent's MCP token | `"~/.config/coordinator/mcp-claude-worker-token"` |
| `claude.end_grace` | duration | `60s` | after `/exit`, a session still running is killed | `"60s"` |
| `claude.review_dirs` | list of paths | none | folders a Claude reviewer may read besides its worktree (where the `rules.review` files are) | `["/etc/coordinator/rules"]` |
| `codex.socket` | absolute path or `~/` | required with `codex` (optional section) | the Codex app-server daemon's socket | `"~/.codex/app-server-control/app-server-control.sock"` |
| `codex.mcp_token_file` | absolute path or `~/` | required with `codex` | the Codex worker agent's MCP token | `"~/.config/coordinator/mcp-codex-worker-token"` |
| `proposer.command` | absolute path | required with `proposer` (optional section) | the drafter's Claude Code, for split proposals of size L issues | `"/home/drafter/.local/bin/claude"` |
| `proposer.user` | Unix user | required with `proposer` | the drafter's own user (never root or the runner's), run through `sudo -n -u` | `"drafter"` |
| `proposer.model` | model name | Claude Code's | the drafter's model | `"sonnet"` |
| `proposer.timeout` | duration | `5m` | a draft taking longer is stopped | `"5m"` |
| `build_host.ssh` | `user@host` | required with `build_host` (optional section; absent, the feature is off) | the build host's account and address, without a port | `"build@build.example.com"` |
| `build_host.port` | whole number, 1 to 65535 | `22` | the port the host is reached at, a forwarded one included; both `ssh` and `rsync` use it | `2222` |
| `build_host.agent_identity_file` | absolute path or `~/` | required with `build_host` | the private key that may only talk to the build agent | `"~/.config/coordinator/build-agent-key"` |
| `build_host.copy_identity_file` | absolute path or `~/` | required with `build_host` | the private key that may only copy files | `"~/.config/coordinator/build-copy-key"` |
| `build_host.known_hosts_file` | absolute path or `~/` | required with `build_host` | the host's key; the entry is for the address and port: `build.example.com ssh-ed25519 …` for port 22, `[build.example.com]:2222 ssh-ed25519 …` for any other | `"~/.config/coordinator/build-known-hosts"` |
| `build_host.connect_timeout` | duration | `5s` | how long a connection may take | `"5s"` |
| `build_host.max_duration` | duration | `15m` | how long a whole remote attempt may take | `"15m"` |
| `push_check.max_file_bytes` | whole number | `5242880` (5 MiB) | a push to a public repository may add or change no larger file | `1048576` |
| `push_check.build_output` | list of name patterns | `[]` | more names refused in a push to a public repository, beside folders named `target*` or `node_modules` and files named `*.o`, `*.rlib` or `*.rmeta`, which always are: no added path may have a part, folder or file name, matching one | `["dist", "*.log"]` |
| `push_check.deny_list_file` | absolute path or `~/` | the one `DENY_LIST_FILE` or git's `leakscan.denyList` names | private words a push to a public repository may not hold (format: `scripts/leakscan.py`); set, the runner does not start unless it is a regular file it can read | `"~/.config/coordinator/deny-list"` |

Workers' pushes to a public repository are checked on the runner's machine, which needs Python 3
for it ([what is checked, and what to do on a refusal](docs/guides/handoffs-conflicts-checks.md#a-refused-push-to-a-public-repository)).

### Environment

`DATABASE_URL` (or the variable `store.postgres.url_env` names), `DATABASE_OWNER_URL` for
`coordinator migrate`, the token variable `tracker.github.token_env` names, the notifier's URL
variable, and `WEB_DIR` to serve the status page from a folder instead of the one built into the
program.

## Deployment

The service and the runner run on one machine (the service listens on loopback only, and the
runner reaches it there). `coordinator go-live` and `coordinator dispatcher` read the service's
settings file with `sudo -n`, and the go-live trial uses `gh` logged in as a maintainer: run them
as the runner's user. [Operations](docs/guides/operations.md) has the details.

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
  turns the dispatcher on after a trial of the workers' token on throwaway branches, in the
  written repositories that are not public (or those named with `-trial-in owner/name,...`; it
  leaves a closed pull request and issue behind); `coordinator dispatcher off -reason "..."` stops
  new worker sessions at once (reviews of open pull requests go on).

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
version may change configuration or behaviour, and `CHANGELOG.md` says how. A workflow publishes
each release from its tag (`CONTRIBUTING.md`, "Releasing"). Use it as a Go module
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
