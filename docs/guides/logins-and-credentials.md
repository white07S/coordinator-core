# Logins and credentials

What a deployment of coordinator-core needs to log in to, which token or secret each part
reads, and how the program warns you before one of them stops working.

The service and the runner run on the same machine: the service listens on loopback only, and the
runner reaches it at `http://127.0.0.1:…`.

```
 maintainer account ── coordinator's GitHub token ──▶ coordinator (service user)
                                                        │  DATABASE_URL ──▶ Postgres
                                                        │  reads usage.dir (read-only)
 machine user ──────── workers' GitHub token ──────┐    │
                                                    ▼    ▼ /runner/v1/sync, /mcp
 Claude Code / Codex logins ───────────────────▶ runner + worker sessions (runner's user)
                                                   writes usage.dir: readings, login checks
```

## The two kinds of GitHub account

| Account | Used by | Rights |
|---|---|---|
| The maintainer's account (the board's owner, `tracker.github.board.login`) | the coordinator's token; `coordinator go-live` and `handoff-push`, run with `gh` logged in as it | Admin on the written repositories; manages access, rulesets and labels; the only one who merges |
| The machine user (`worker` in the repositories file) | every worker session, through the workers' token | **Write**, never Maintain or Admin |

The coordinator itself acts on GitHub as the maintainer's account: it mirrors the watched
repositories and the board, and writes labels, comments, board fields, issues and links, all
through its outbox and only inside the write scope
([DESIGN §3](../DESIGN.md#deployment-and-write-scope)).

### The machine user, and why it cannot merge

Workers push branches and open pull requests as the machine user. They must never be able to
merge their own work. With Write alone they could (a Write collaborator may merge a pull request
that needs no approval), so each written repository needs a **branch ruleset** that:

- is active and targets branches, for both the default branch (`~DEFAULT_BRANCH`) and
  `refs/heads/coordinator-trial-base-*` (the go-live trial's base branches), excluding nothing;
- requires a pull request, with merge commits as the only allowed merge method;
- blocks force pushes;
- restricts updates;
- lets only the repository role Admin bypass it.

The update restriction is what stops the machine user: only a bypassing Admin can then update the
default branch, merges included. Every worker pull request is reviewed by the other provider and
merged by a maintainer. `coordinator review-gate <repo> <pull>` prints the merge gate's checks for
one pull request.

The coordinator never writes rulesets or collaborator access. You manage them, and
`coordinator go-live check` reads them (see [Operations](operations.md#going-live)). Rulesets on a
private repository need a paid GitHub plan; the check stops at once with
"GitHub plan supports rulesets" failing when the plan has none.

Set the login in the repositories file:

```json
{"worker": "acme-bot", "watch": ["acme/shop"], "write_scope": [{"repository": "acme/shop"}]}
```

The review stage reviews the pull requests whose author is this login, and those a maintainer
opened for a worker's handed-off commit (see the hand-off guide).

## Tokens and secrets

None of these goes in a configuration file. The files name the variable or the file that holds
each one.

| Secret | Read by | Where it is read | Notes |
|---|---|---|---|
| The coordinator's GitHub token | the service, `review-gate` and the other maintainer commands | the variable `tracker.github.token_env` names (read first), else the file `tracker.github.token_file` | The maintainer's account. It reads the watched repositories and the board, and writes to the written repositories and the board. |
| The workers' GitHub token | the runner, which hands it to each session as `GH_TOKEN`; `go-live` for its checks and trial | the runner's `github_token_file`, mode `0600` | The machine user's. It needs only push and pull requests. Leave out issue writes and workflow changes (below). |
| The runner's agent token | the runner | the runner's `token_file` | Made with `agenttoken` for the agent `coordinator.dispatcher.runner`. The runner's API accepts only this token. |
| The worker agents' MCP tokens | the runner, written into each session's MCP configuration | the runner's `claude.mcp_token_file` and `codex.mcp_token_file` | One per worker agent in `coordinator.dispatcher.workers`. |
| Other agents' MCP tokens | sessions you start yourself | wherever you keep them | Any agent that calls `/mcp`. |
| The app role's database URL | the service, `agenttoken`, and every command that opens the database | the variable `store.postgres.url_env` names (`DATABASE_URL` in the examples) | Role `<database>_app`. |
| The owner role's database URL | `coordinator migrate` only | `DATABASE_OWNER_URL` | Keep it out of the service's environment. |
| The notifier's URL | the service | the variable `notifier.alertmanager.url_env` names (`NOTIFY_URL` in the examples) | Alertmanager's alerts API. A configured notifier whose variable is unset stops the start. |

With `examples/systemd/coordinator.service`, the service's secrets live in
`/etc/coordinator/env` (mode `0600`), for example:

```sh
DATABASE_URL=postgres://coordinator_app:change-me-app@127.0.0.1:5432/coordinator
COORDINATOR_GITHUB_TOKEN=<the maintainer account's token>
NOTIFY_URL=http://127.0.0.1:9093/api/v2/alerts
```

The unit sets `ProtectHome=true`, so the service cannot read a `token_file` under a home folder.
Use the variable there.

### The workers' token: what to leave out

`go-live on` runs a trial with this token (see [Operations](operations.md#going-live)). It must be
able to clone over HTTPS, push a branch and open a pull request. It must be refused when it
pushes to a protected base, merges, labels an issue or comments on one.

- **Issue writes.** A worker writes only its branch and its pull request. The coordinator does
  the issue's labels and board fields. If your token type cannot leave out issue writes, run
  `go-live on -issue-writes warn`: the trial then reports those writes as WARN instead of failing.
- **Workflow changes.** Without the right to change `.github/workflows`, GitHub refuses a
  worker's push that touches them. The worker hands the commit off instead. You get the notice
  `worker-handoff-<repo>-<n>`, and a maintainer runs `coordinator handoff-push <repo> <issue>` in
  a checkout of the repository. It reads the runner's file at `config/runner.json`.

Sessions run as the runner's user with permissions skipped. Giving them the worker's token only
is a convention, not a security boundary: a session that set out to could reach that user's own
logins. For a real boundary, run the runner as a user that holds only the worker's token, its
own checkouts and its own logins
([DESIGN §9](../DESIGN.md#9-the-dispatcher), "The runner's start").

### Agent tokens from `agenttoken`

Every MCP client authenticates as an *agent*, with a bearer token. Make one with:

```sh
go run ./cmd/agenttoken -config /etc/coordinator/coordinator.json <agent> <claude|codex|other> [enable]
```

- It needs the app role's URL in the environment, like the service.
- It prints the token once, on standard output. Only its hash is stored, in the configuration's
  database and schema.
- Agent names are lower-case letters, digits and dashes, starting with a letter (2 to 41
  characters). The provider is fixed when the agent is
  first made, and a later call with another provider is refused.
- Running it again for the same agent replaces the token, and the old one stops working. Use this
  to rotate a token.
- `enable` re-enables a disabled agent as it replaces the token.

A deployment with the dispatcher needs at least these three:

```sh
go run ./cmd/agenttoken -config /etc/coordinator/coordinator.json runner other        > ~/.config/coordinator/runner-token
go run ./cmd/agenttoken -config /etc/coordinator/coordinator.json claude-worker claude > ~/.config/coordinator/mcp-claude-worker-token
go run ./cmd/agenttoken -config /etc/coordinator/coordinator.json codex-worker codex   > ~/.config/coordinator/mcp-codex-worker-token
chmod 600 ~/.config/coordinator/*-token
```

Each name must match the configuration (`coordinator.dispatcher.runner`,
`coordinator.dispatcher.workers.<provider>.agent`), and each file the runner's file.
`go-live check` reads every one of these files and checks that its token belongs to the agent
named there. Review sessions get a token of their own for each review; you make none for them.

## The Claude Code and Codex logins

Unattended workers run on the logins of the runner's user, on the runner's machine:

- **Claude Code:** logged in with `claude auth login`. Remote control needs a claude.ai login.
  Claude Code asks once per checkout whether to trust it, and a session would wait at that
  question. The runner refuses to start a Claude worker in a checkout that `~/.claude.json` does
  not trust, so open Claude Code once in each checkout the runner's file lists and accept.
  `go-live check` checks every checkout.
- **Codex:** logged in with `codex login`. The runner talks to the Codex app-server daemon at the
  runner's `codex.socket`.

Only you can renew these logins. The coordinator watches them so that a login that has expired
or stopped working is seen before it costs work.

### Login checks

The coordinator cannot run `claude` or `codex` itself: it runs as its own user with the home
folders hidden. Your deployment checks the logins as the runner's user, for example with a timer
every 15 minutes, and writes `auth/claude.json` and `auth/codex.json` in `usage.dir`:

```json
{"schema_version": 1, "tool": "codex", "checked_at": 1767225600,
 "logged_in": true, "expires_at": null, "works": true, "error": null}
```

| Field | Meaning |
|---|---|
| `schema_version` | `1`; any other value is ignored |
| `tool` | `claude` or `codex`; must match the file's name |
| `checked_at` | Unix seconds; required; more than 5 minutes in the future is ignored |
| `logged_in` | `true`, `false`, or `null` when the check could not tell |
| `expires_at` | Unix seconds, or `null` when the provider gives no expiry |
| `works` | whether an authenticated call succeeded; `null` when none was made |
| `error` | short error text, or `null`; at most 200 characters are kept. With `logged_in: true` and `works: false`, an error that starts with `RuntimeError` means the server refused the call. Any other error (a timeout, a closed pipe) is no evidence against the login |

Claude: from `claude auth status` (logged in, expiry). No call without a model turn proves that a
Claude login works, so leave `works` null. Codex: from the app server (`account/read`), with
`works` set by whether `account/rateLimits/read` succeeds. Codex gives no expiry. Never put an
e-mail address, an organisation or a token in these files. The full contract is in
[DESIGN §8](../DESIGN.md#8-budget-readings-gate-logins-sessions), "Logins".

Turn the watch on with `coordinator.auth`. It needs `usage.dir`, and with a notifier, the route
`notifier.alertmanager.routes.auth`:

```json
"auth": {"warn_before": "120h", "stale_after": "45m"}
```

Every minute the leader stores each new check, then judges each provider:

| State | When |
|---|---|
| failed | the newest expiry any check reported has passed, or the last two checks are fresh and both say it does not work (logged out, or an authenticated call refused by the server) |
| expiring | that expiry is within `warn_before` |
| unknown | no check, the last one older than `stale_after`, a check that could not tell, or one bad check alone |
| ok | otherwise |

A single bad check, a timeout or a tool that would not start is not proof of a failed login.

With a `coordinator.budget` that names the provider, a **failed** login is part of the budget
gate (without one, it is reported but holds nothing back): that provider gets no new claims (the reason starts
with `login:`), its issues that prefer it go to the other provider, and running sessions are left
alone. An unknown login holds nothing back.

### Notices

All of these go to the notifier. The `auth-*` notices use the route `notifier.alertmanager.routes.auth`,
the token notices the route `dispatch`.

| Notice | Severity | Fires | What to do |
|---|---|---|---|
| `auth-expiry-<provider>` | warning | from `warn_before` ahead of the login's expiry until it is renewed, past the expiry too | `claude auth login` or `codex login` as the runner's user |
| `auth-failed-<provider>` | critical | while the login is failed | log in again, as above |
| `auth-unchecked-<provider>` | warning | while there is no check younger than `stale_after` | fix your login checker; until it runs, a renewal or a failure goes unseen |
| `worker-token-expiry` | warning | from 14 days before the workers' token expires | put a new token of the machine user in `github_token_file` (`0600`) and restart the runner |
| `owner-token-expiry` | warning | from 14 days before the date in the repositories file's `owner_token_expires` | renew the maintainer token that manages the repositories' settings, and write its new date there |

The runner reads the workers' token's expiry from GitHub every six hours and sends it to the
coordinator. A token without an expiry raises no notice. `owner_token_expires` is a date you
declare (`"2030-01-31"`); the program does not ask GitHub for it.

The program does not watch the coordinator's own GitHub token. When that token stops working,
polling and writes fail. The status page then shows the mirror going stale ("mirror polled … ago")
and failed writes.

On the status page, each provider's card has a **Login** line: Logged in, Expiring, Failed or
Unknown, with the expiry and the time of the last check, or "not watched" without
`coordinator.auth`. A failed or expiring login is also listed at the top, under what needs a look.
