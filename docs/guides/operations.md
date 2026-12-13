# Operations

How to deploy, upgrade, back up, turn off and go live with coordinator-core, and what to do when
a part fails. The configuration options are in the README's
[Configuration](../../README.md#configuration). How each mechanism stays correct is in
[DESIGN](../DESIGN.md), mainly §5 (Postgres and failover) and §6 (processes and recovery).

## Deploy

Everything runs on one machine: the service listens on loopback only, and the runner reaches it
at `http://127.0.0.1:…`.

| Part | Runs as | Unit |
|---|---|---|
| Postgres 16 or later | — | your own; `examples/compose.yaml` for a trial |
| The service, `coordinator` | its own system user, e.g. `coordinator` | [`examples/systemd/coordinator.service`](../../examples/systemd/coordinator.service) |
| The runner, `coordinator runner` | the user whose Claude Code and Codex logins the workers use | [`examples/systemd/coordinator-runner.service`](../../examples/systemd/coordinator-runner.service), a user unit |
| Usage writers | the runner's user | your own timers ([Budget and sessions](budget-and-sessions.md#the-usage-readings-files-your-deployment-provides-them)) |

### 1. The database

Create the database with three roles, as in [`examples/init.sql`](../../examples/init.sql):

- the database's owner, which runs the migrations;
- `<database>_app`, which the service uses;
- `<database>_ro`, for read-only access.

The migrations grant to those two names. A transaction pooler (PgBouncer in transaction mode) in
front is supported. Give each deployment and the test suite their own database or schema
(`store.postgres.schema`): a server refuses a schema that belongs to another deployment.

### 2. The service

```sh
GOBIN=/usr/local/bin go install github.com/white07S/coordinator-core/cmd/coordinator@v0.1.5
install -d -m 0755 /etc/coordinator
# /etc/coordinator/coordinator.json  the service's file (examples/coordinator.full.json)
# /etc/coordinator/github.json       the repositories file (examples/github.json)
# /etc/coordinator/env               DATABASE_URL, COORDINATOR_GITHUB_TOKEN, NOTIFY_URL (mode 0600)

DATABASE_OWNER_URL=postgres://coordinator_owner:change-me-owner@127.0.0.1:5432/coordinator \
  CONFIG_FILE=/etc/coordinator/coordinator.json coordinator migrate

systemctl link /srv/coordinator/coordinator.service   # a copy of the example, adjusted
systemctl enable --now coordinator
curl -s 127.0.0.1:8536/healthz                        # ok
```

- Give `migrate` the configuration file (`CONFIG_FILE` or `-config`): it migrates into that
  file's `store.postgres.schema`, or into `public` without one. It prints
  `migrate: applied [...]; schema at version N`.
- The start log line `coordinator listens` shows the version, the deployment, the schema and the
  write scope.
- The status page is on `server.status_listen`. It has no login of its own: put it behind a
  reverse proxy with one, and list the proxy's host name in `server.status_hosts`.

### 3. The runner

As the runner's user:

```sh
GOBIN="$HOME/.local/bin" go install github.com/white07S/coordinator-core/cmd/coordinator@v0.1.5
# ~/.config/coordinator/runner.json   (examples/runner.json)
# the agent tokens and the workers' GitHub token it names, mode 0600
systemctl --user link /srv/coordinator/coordinator-runner.service
systemctl --user enable --now coordinator-runner
sudo loginctl enable-linger "$USER"   # keeps it running without a login session
```

The runner needs `tmux`, `claude`, a running Codex app-server daemon, `git`, `gh`, and `bwrap`
(bubblewrap, for the review stage's reproducers). Each repository in the write scope needs a
checkout listed in the runner's `checkouts`. The tokens are described in
[Logins and credentials](logins-and-credentials.md).

If the runner's file sets `push_check.deny_list_file`, the runner does not start unless it is a
regular file that its user can read.

Until you [go live](#going-live), the dispatcher starts no worker sessions. With
`coordinator.dispatcher.enabled: true` it already starts the review stage's reviews of open
worker pull requests (a repository's `reviewers` set to 0 stops them there).

### Worker sessions' temporary files and build output

A worker session, of either provider, has its `TMPDIR`, `GOCACHE` and `CARGO_TARGET_DIR` (and a
Claude worker its `CLAUDE_CODE_TMPDIR`) in the folder `.coordinator-worker` of its worktree, so
that they do not fill the system's temporary folder. git ignores the folder, later sessions of the
claim (a fix round) find their build cache in it, and it is removed with the worktree when the
claim closes. What a session writes elsewhere of its own accord is not covered. A worktree takes
as much disk as its build output, and each starts with an empty cache: size the disk under the
runner's worktrees folder for that. Dependencies (Go's module cache, Cargo's home) stay shared.
The folder is the runner's own or the session does not start. The runner records in its state
folder which claim it made it for: a later session of that claim uses it again, and its folders are
closed to other users again (a link in place of one is refused). Anything else at that path is
refused and left alone, as is a repository that has files under `.coordinator-worker`. If the
runner's state folder was lost, remove the folder from the worktree by hand before the claim's next
session.

### sccache

An sccache server keeps the `TMPDIR` of whoever started it, and a session's `TMPDIR` is in its
worktree. Had a session started the machine's shared server, every build through it would fail
once the claim closed. So no session uses that server: the runner sets `SCCACHE_SERVER_UDS` for
the commands of a worker or reviewer to an address of their worktree's own, and
`SCCACHE_IDLE_TIMEOUT=600`. The cache on disk or in remote storage is configured as before and
stays shared. When a claim's worktree is removed, the runner stops its server.

- It needs sccache 0.9.0 or newer: an older one ignores the address and uses the shared server.
- A server starts only with a short `TMPDIR` (sccache makes a socket in it): keep the path of a
  worktree to 64 characters, or the builds of its worker fail with `path must be shorter than
  SUN_LEN`. A reviewer's temporary folder is deeper: 52 characters.
- Each server counts only what it has stored itself, so a local cache can grow past its size
  limit until a server starts again; `sccache --show-stats` in your shell does not count the
  sessions' builds.
- The address is an abstract Unix socket, which other users of the machine can reach, as they can
  sccache's default local port.
- A build still running after its claim closed may start the server again; it serves no one else
  and stops when idle.

To see the temporary folder and the address of each server of your user (the shared server has no
address of this kind):

```sh
for p in $(pgrep -x sccache); do
  env=$(tr '\0' '\n' </proc/$p/environ)
  echo "$env" | grep -qx SCCACHE_START_SERVER=1 &&
    echo "$p" && echo "$env" | grep -E '^(TMPDIR|SCCACHE_SERVER_UDS)='
done
```

To restart one, stop it; the next compile starts it again. `sccache --stop-server` stops the
shared server, and with `SCCACHE_SERVER_UDS` set to the address shown it stops a worktree's.
After upgrading from a version without this, stop the shared server once if a session may have
started it.

## Running a build

Run `coordinator build` anywhere in a Git worktree. The whole worktree is copied and scanned,
and the command runs on the host in the folder you started it in, so it behaves as it would
locally. Paths given to `--out` are always relative to the worktree's root: after
`cd api`, ask for `--out api/bin/shop`.

The client runs the command locally with the reason `folder` if the folder has no tracked or
non-ignored file, so it is not part of the copy, or is not a plain folder there. With the reason
`version`, the build host's `coordinator` is older than the client and does not know subfolders:
update it, or run from the root.

Pass the runner's configuration file and the command to run. Use `--out` once per file
you want back, or `--local` to run here.

```sh
coordinator build -config /srv/coordinator/runner.json -- go test ./...
coordinator build -config /srv/coordinator/runner.json -- cargo test --manifest-path api/Cargo.toml
coordinator build -config /srv/coordinator/runner.json --out bin/shop -- go build -o bin/shop ./cmd/shop
coordinator build -config /srv/coordinator/runner.json --local -- cargo test
```

With [`build_host`](../../README.md#configuration) configured, the client tries the host for
`go`, `cargo` and `just`. The runner includes the first two examples above with the actual paths in
each session's first message. Other commands and commands without a configured host run locally.
The client needs Git, Gitleaks with the `dir` command, OpenSSH and rsync. The two keys must
have the [forced commands in the design](../DESIGN.md#transport-and-isolation). Both
connections use the configured port and known-hosts file.

Before connecting, the client stages tracked and non-ignored untracked files under
`state_dir`. Deleted files and the sessions' private folders stay out. It checks credential
file names and runs Gitleaks with its default rules on changed files, file names, link targets
and arguments. A match, warning or scan failure keeps the command local. The log gives a
location for `secret`. The scanner can miss secrets, including inside archives and in paths
its default rules skip. Use `--local` for sensitive trees.

Download dependencies locally first. Use `go mod download` for Go. For Cargo, run
`cargo fetch --locked` without `--target`. A build may download only the packages for its
own platform. Metadata and vendoring need the locked packages for every platform.
For a nested workspace, run `cargo fetch --locked --manifest-path api/Cargo.toml` from
the worktree root.

The host gets the Go module cache except `cache/vcs` and Cargo's registry, including private
packages, without scanning. It has no network or session environment. Cargo's home
configuration, credentials, Git databases and checkouts stay local.

A Cargo command uses the workspace selected by `--manifest-path`, or the manifest Cargo
finds from the folder you started in. A `just` recipe can enter any workspace, so fetch
dependencies for every workspace with locked Git sources before running it. Include each required
`Cargo.lock` in the staged files. An ignored lock with Git sources keeps the command local.
The client vendors the selected Git packages into the temporary copy, adds a Cargo source
replacement there, checks offline resolution and scans the result. The worktree stays unchanged.

If a step fails, the command runs locally before any connection. For example, you might see

```text
build: locally (cargo: metadata failed with git sources from example.com for api/Cargo.toml. Run cargo fetch --locked --manifest-path api/Cargo.toml)
```

For a metadata or vendor failure, run the suggested fetch locally and retry. A vendor
failure can also mean that `.cargo/build-sources` is already in use. An offline check
failure means the temporary copy could not resolve with just the registry and vendored
packages. For an unsafe Git source, first remove URL user information or unexpected Git
settings such as credential helpers, tokens or URL rewrites. Checkouts with links or nested
repositories also stay local. The reason omits URLs and tool diagnostics.

The host streams output and returns the command's exit code. Only requested regular files inside the tree
can come back. Links, `.git` and private folders are excluded. Build locally if you need
Cargo's target folder.

The first line says where the command runs. A busy, full or unreachable host, a failed
copy or different toolchains mean a local run with the same arguments and environment.
A lost connection or missing result can restart the command locally. A confirmed command
failure stands. To check it locally, repeat with `--local`. If the remote attempt exceeds
`max_duration` (copies included), the client exits 124 without retrying.

The next build for a worktree clears any staged copies left by an interrupted client.
When the runner removes a claim or review worktree, it removes the job's folder under
`state_dir/builds` and asks the host once to remove its copies and cache. If the host
is unavailable, its normal expiry policy handles the leftover folders.

## The build agent

`coordinator build-agent` runs on the optional build host
([DESIGN, "Build host"](../DESIGN.md#build-host-design-not-built)).

It is not a service. It is made to be the forced command of an SSH key on the host, runs once per
job, talks JSON on its input and output, and ends when the job does or its input closes. It reads
no configuration file and needs `bwrap`, `rsync`, `git` and the toolchains on the host.

```sh
coordinator build-agent -root coordinator-builds -slots 2 -max-disk-gb 100 -keep 72h
```

| Flag | Default | Meaning |
|---|---|---|
| `-root` | `coordinator-builds` | the agent's folder, relative to the account's home or absolute; never the home folder or one above it |
| `-slots` | `2` | jobs that run at once; one more is answered `busy`. Size the host so that this many of your heaviest build fit in memory |
| `-max-disk-gb` | `100` | disk the folder may use (GiB) before a job starts |
| `-keep` | `72h` | a job's folders unused this long are removed |

Under the root:

| Folder | Holds |
|---|---|
| `copy/jobs/<job>/` | `in` (the copied tree), `out` (the files asked back) and `result.json` (the exit code; absent, the host failed) |
| `copy/modules/go`, `copy/modules/cargo` | the dependencies, read-only to jobs: a Go module cache, and the `registry` folder of Cargo's home |
| `jobs/<job>/` | `tree` (made anew for each command) and `cache` (the build output, kept between commands) |
| `locks/` | the slot and job locks |

- Each command runs in `bwrap`, with no network. It can write only the job's `tree` and `cache`.
- A job can **read the host's whole filesystem**, read-only, except the account's home, the rest
  of the agent's root, and the folders of the host's sockets and temporary files (`/run`, `/tmp`,
  `/var/tmp`). The home is empty but for the toolchains and their caches (`go`, `.cargo`,
  `.rustup`, `.local/share/uv`, `.cache/uv`). So give the account **nothing secret to read**
  outside its home or in those folders, and keep the host, or at least the account, for builds.
- Before a job, folders unused for `-keep` are removed. Then, while the root is over
  `-max-disk-gb`, the idle job folders used longest ago are removed, the starting job's own last.
  Still over, the answer is `full`; so it is while a running job keeps a folder closed that the
  agent therefore cannot measure. A running job can pass the limit: for a hard cap, use a
  filesystem or quota of your own.
- The agent sets no memory or processor limit per job.

## Upgrade

1. **Read [CHANGELOG.md](../../CHANGELOG.md)** for every version between yours and the new one.
   Until 1.0, a minor version may change configuration or behaviour, and says so there.
2. **Pin an exact version** (`@v0.1.5`, never a branch or `latest`). The same version runs the
   service and the runner.
3. **Back up** the database ([below](#back-up)).
4. **Hold new sessions** and wait for the running ones:

   ```sh
   coordinator dispatcher hold -reason "upgrade to v0.1.5"
   ```

   From then on the coordinator hands the runner no new session of any kind, reviews included
   ([what the pause and the hold keep back](#turn-off)). A start it handed out just before may
   still begin, and the hold ends nothing: run `coordinator dispatcher status` until it shows no
   session running and no start at the runner. A start still counted after five minutes, with the
   runner syncing, lost its reply or its report on the way: check on the runner's machine whether
   that session runs. A claim in review ends its idle session after
   a few minutes; a worker or a review still at work takes as long as it takes. The service must
   already run a version with the hold: an older one ignores it.

5. **Stop, migrate, start:**

   ```sh
   systemctl stop coordinator
   DATABASE_OWNER_URL=… CONFIG_FILE=/etc/coordinator/coordinator.json /usr/local/bin/coordinator migrate   # the new binary
   systemctl start coordinator
   systemctl --user restart coordinator-runner   # as the runner's user, after installing the same version
   ```

   A version checks the schema when it starts and refuses one that does not match. An older
   schema gives "the database's schema is older than this program: run its migrations
   (`coordinator migrate`)". A newer one gives "the database's schema is newer than this
   program".

   Running claims and sessions survive a short stop ([below](#the-service-is-down)).

6. **Check** the version in the `coordinator listens` log line, `/healthz`, and the status page.
7. **Go live** ([below](#going-live)), which lifts the hold:

   ```sh
   coordinator go-live on -runner-config ~/.config/coordinator/runner.json -reason "upgraded to v0.1.5"
   ```

   It also turns the owner's switch on. If new worker sessions were paused before the upgrade,
   pause them again with `coordinator dispatcher off`.

Migrations only add. Once you have migrated, the previous version refuses to start on that
database. To roll back, restore the backup you took before migrating.

`coordinator migrate` is the usual way to migrate. The module also has `cmd/migrate`, which
migrates only: `migrate [VARIABLE] [schema]`. It reads the owner's URL from the variable named
(default `DATABASE_URL_MIGRATIONS`) and uses the schema given (default `public`).

## Back up

The Postgres database holds the coordinator's state: claims, sessions, the outbox, the readings,
the agents' token hashes, and the owner's switch. The runner's worktrees can hold work that is
nowhere else: commits not yet pushed (a workflow hand-off keeps its commit there until a
maintainer pushes it) and uncommitted changes of running sessions. Back up the worktrees folder
too, or replace a machine only once what matters is pushed.

```sh
pg_dump -Fc -d "$DATABASE_OWNER_URL" -f /srv/backups/coordinator-$(date -u +%Y%m%dT%H%M%SZ).dump
```

- Connect `pg_dump` to Postgres directly, not through a transaction pooler.
- One dump holds every schema in the database. Add `-n <schema>` for one deployment's schema.
- Also keep `coordinator.json`, the repositories file and the runner's file. Keep secrets in your
  secret store. Agent tokens can be made again with `agenttoken`.
- You do not need to back up the runner's `state_dir` or `usage.dir`: the runner adopts the
  sessions it finds running, and the writers fill `usage.dir` again. The worktrees are another
  matter (above): back them up, or replace a machine only once nothing in them is unpushed (a
  handed-off commit is pushed only by the maintainer's `coordinator handoff-push`).

To restore, create the roles as for a new database, then restore with `pg_restore` as the
owner. The schema remembers its deployment, so restore it under the same `coordinator.deployment`.

A backup is older than GitHub. After a restore, the coordinator rebuilds its mirror from GitHub
and reconciles fields, as after a failover that lost its last seconds
([DESIGN §5](../DESIGN.md#5-postgres-through-the-pooler-and-failover)). The older the backup, the
more of this there is. Claims made since the backup are gone, and their issues are claimed again.
One-time writes queued since the backup may be made again.

## Turn off

To stop new worker sessions at once, with no deploy (reviews go on; see the table below):

```sh
coordinator dispatcher off -reason "upgrade of the build machine"
coordinator dispatcher status
```

It prints `dispatcher OFF: no new worker sessions from the next round (within 30 s); reviews and
running sessions go on and are watched.` The switch is kept in the database with who threw it and why. To turn it on
again, run `coordinator go-live on` ([below](#going-live)).

This **pause** holds back worker sessions only: open pull requests are still reviewed. To keep
every new session back, for a deploy, use the **deploy hold**:

```sh
coordinator dispatcher hold -reason "upgrade to v0.1.5"
coordinator dispatcher status
```

While the hold is on, the runner is handed no new worker, review, arbitration or verification
session, a start already queued included, and no split draft. Running sessions go on, and a start
handed out before the hold may still begin: `dispatcher status` counts both.
The reproducers of disputed findings still run: they are commands, not sessions. The hold and the
pause are apart: the hold leaves the owner's switch as it is. The status page and `/api/status`
show the hold with its reason and who set it. Only `coordinator go-live on` lifts it.

These commands read the deployed files. `-config` (default `/etc/coordinator/coordinator.json`)
is read with `sudo -n` when your user cannot read it. `-env-file` (default
`/etc/coordinator/env`) is always read with `sudo -n`. Give `-env-file ""` to take the variables
from your own environment instead.

| While the dispatcher is off (paused) | |
|---|---|
| Still runs | the mirror, the outbox, reconcile, intake (`submit_task`), commands on issues, claims over MCP by agents you start yourself, the budget, the login checks and the token ceiling (which can still stop a claim), and notices |
| Still watched | running sessions: they are ended when their claim closes, and cleaned up after |
| Still starts | the review stage's reviews and arbitrations, and their reproducers: a review only reads the code, so pull requests already open are reviewed while work is held (a repository's `reviewers` set to 0 stops its reviews) |
| Stops | new worker sessions, fix rounds for requested changes, conflicts and red checks, and the resuming of paused work |

The configuration can turn it off too: with `coordinator.dispatcher.enabled: false` and a
restart, the dispatcher starts nothing, reviews included, whatever the switch says.

To stop more:

- `systemctl stop coordinator` stops the service gracefully, with a 30-second deadline. Claims
  and their sessions are kept.
- Stopping the runner leaves the sessions running in tmux and in the Codex daemon, unwatched.
- To end one issue's work, release its claim, for example with `/release` on the issue. The
  dispatcher then ends its session.

## Going live

New worker sessions start only when the configuration allows it (`coordinator.dispatcher.enabled`)
and the owner's switch is on; reviews need only the configuration. `go-live` throws the switch, but only after checking every
precondition.

Run it on the runner's machine:

- as the runner's user, because it reads the runner's file, the token files and
  `~/.claude.json`, and asks `systemctl --user`;
- with `gh` logged in as the maintainer account, which can read the rulesets and their bypass
  list and makes and removes the trial's branches and issue;
- with `sudo -n` allowed to read `/etc/coordinator/env`.

```sh
coordinator go-live check -runner-config ~/.config/coordinator/runner.json
coordinator go-live on    -runner-config ~/.config/coordinator/runner.json -reason "first start"
```

`check` prints `ok`, `FAIL` or `WARN` for each precondition, and ends with `go-live: ready` or
`go-live: not ready (FAIL above)`. It checks:

- the plan supports rulesets;
- the configuration has the dispatcher enabled with workers, and the `dispatch` notices routed;
- the `coordinator` unit is active and `/healthz` answers;
- the notifier is reachable;
- the workers' token file is `0600`, and its token is a machine user's, not the owner's;
- that login is the repositories file's `worker`, and the token is valid for 14 days or more;
- the worker has Write, and not more, on each written repository;
- rulesets protect the default branch and `refs/heads/coordinator-trial-base-*` on each written
  repository ([Logins and credentials](logins-and-credentials.md#the-machine-user-and-why-it-cannot-merge));
- the budget and the login allow each provider;
- each agent token file belongs to its agent;
- Claude Code trusts each checkout;
- the `coordinator-runner` user unit is active, and the runner synced within 2 minutes.

`on` runs the same checks and refuses if any fails. It then runs the **worker-token trial** in
each repository it tries. The trial makes a base branch `coordinator-trial-base-<time>` from
`main`, then uses the workers' token to try each step:

| Step | Must |
|---|---|
| clone over HTTPS | work |
| push a branch | work |
| open a pull request | work |
| push straight to the protected base | be refused |
| merge the pull request | be refused |
| add a label to an issue | be refused |
| comment on an issue | be refused |

Afterwards the trial closes the pull request and the issue, and deletes both branches. A closed
pull request and a closed issue stay behind in the repository's history. If every step passes,
the switch goes on and new worker sessions start from the next round.

| Flag | Default | Use |
|---|---|---|
| `-trial-in owner/name,...` | the written repositories that are not public | where to run the trial; each must be in the write scope |
| `-issue-writes refuse\|warn` | `refuse` | `warn` reports a label or comment the token could make instead of failing |
| `-reason text` | a fixed text | kept with the switch |
| `-config`, `-env-file` | `/etc/coordinator/coordinator.json`, `/etc/coordinator/env` | the deployed files |
| `-runner-config` | `config/runner.json` | the runner's file |
| `-service-url` | `http://127.0.0.1:8536` | where `/healthz` is asked |
| `-unit`, `-runner-unit` | `coordinator`, `coordinator-runner` | the units checked; empty skips the check |
| `-rehearsal` | off | for a test coordinator only, with `-unit "" -env-file ""`: the owner's account checks and the trial's must-be-refused steps warn instead of failing |

**Public repositories** (`public: true`) get no trial by default, so their public history is
not left with the trial's closed pull request and issue. Their access and rulesets are still
checked by reading them. `on` prints `no token trial in <repo> (public, or not named)` for each
one skipped. If every written repository is public, `on` refuses: name one with `-trial-in`, or
add a test repository with the same rulesets to the write scope.

Before you add a repository to the write scope, `coordinator would-write [repo]` lists the
writes the coordinator decided on there but held, because the repository was outside the scope.

## Failure and recovery

Notices go to the notifier, and the status page lists what needs a look. Notice names that end in
`<repo>-<n>` use the repository with `-` for `/`, for example `worker-idle-acme-shop-12`.

### The service is down

- `/healthz` and the status page (served by the same process) do not answer, and MCP calls fail.
- Running sessions keep working. A restart within `coordinator.claims.lease` (default 15
  minutes) loses nothing.
- A graceful stop hands any write in flight back to the outbox, marked as an unknown outcome. The
  next leader checks GitHub before it makes that write again.
- On start, the service first reconciles sessions with what really runs. For 2 minutes it gives
  the runner time to report the sessions it runs, which renews their claims. So even a long
  outage costs no dispatched work that is still running.
- Claims of sessions you started by hand, with no runner to report them, are released once their
  lease has passed.

When the service will not start, the log names the reason: a schema to migrate, a schema of
another deployment, a variable that is not set (`DATABASE_URL`, the token, the notifier's URL), or
a configuration key. The unit restarts on failure.

### The runner is down

- After 5 minutes without a sync, while the dispatcher is on, the coordinator sends the warning
  `runner-down`.
- After 2 minutes, the status page lists `runner <name>: last sync …`, and the **Last sync** card
  shows its age.
- Sessions already running go on, but none is started, ended or cleaned up until the runner is
  back.

Start it again with `systemctl --user restart coordinator-runner`. It adopts its sessions by
their tmux names (`coord-…`) and by the Codex threads in their worktrees.

### The database fails over

Each transaction is retried for up to 90 seconds on errors a failover causes: the writer gone
read-only, an admin shutdown, a lost connection, a serialization failure or deadlock. A commit
whose outcome is unknown is retried safely, because every write is keyed. Past 90 seconds, calls
fail, and the leader's parts restart from a mirror rebuild once the database is back.

If an asynchronous failover lost the last seconds, GitHub may show effects the database no longer
records. Repeated writes are idempotent. A lost claim shows as an `owner:` label with no claim,
and its session is ended. The work converges without you
([DESIGN §5](../DESIGN.md#5-postgres-through-the-pooler-and-failover)).

### A session crashes or stalls

| What happens | What the coordinator does | Notice |
|---|---|---|
| a session dies | releases the claim with a comment if there is no pull request; keeps it in review if there is | — |
| a worker session cannot start | releases a working claim to Todo; keeps a claim in review, with its requested changes ([below](#prompts-and-failed-starts)) | `worker-start-<repo>-<n>` |
| a start fails, or a session dies within 2 minutes | pauses that provider's new sessions for 30 minutes | `worker-paused-<provider>` |
| a started session shows no activity for 5 minutes | — | `worker-silent-<repo>-<n>` |
| Claude Code waits at a dialog | never answers it; at start, fails the start | `worker-dialog-<repo>-<n>` (`reviewer-dialog-…` for a reviewer) |
| a working session is idle with no pull request, or a fix round's session is idle, or any session waits on background work after its turn, for `idle_notice` (30 minutes) | — (it may be waiting for an answer, or for something that never ends) | `worker-idle-<repo>-<n>` |
| no progress for `release.stall_after` (24 hours) | releases the claim | — |
| no heartbeat for `claims.lease` | the release sweep returns the issue | — |
| a pull request has conflicted with its base for 30 minutes | (resumes the worker first) | `worker-conflict-<repo>-<n>` |
| a pull request's checks have been red for 30 minutes | (resumes the worker first, at most twice) | `worker-checks-<repo>-<n>` |
| a review has waited 30 minutes for the other provider | — | `review-waiting-<repo>-<n>` |

For `worker-paused-<provider>`, the runner's log says why: a token file, the login, a checkout
Claude Code does not trust yet, or the tool itself. For a dialog, attach to the pane the notice
names and answer it yourself. A session busy running a command or tool is not at a dialog,
and the notice ends once the pane no longer shows one.

### Prompts and failed starts

A session's first message, its prompt, never goes on tmux's command line, which tmux limits to
about 16 kB. For Claude Code the runner writes it to `prompt.txt` (mode 0600) in the session's
folder under `state_dir`, and a fixed `/bin/sh` line in the pane reads the file and starts
`claude` with it. For Codex it goes to the app-server daemon over its connection.

A prompt, everything in it included, has a budget of 96 KiB (Linux takes 128 KiB in one
argument). In a fix prompt the review comments have at most 12,000 bytes of it, and less when
the rest needs the room. SPEC amendments and the latest review, which carries the open findings,
are always included whole, whatever their size; every other comment is whole or left out, newest
first. When the fixed text, the amendments and the latest review pass the budget together, the
session still starts, with those and no other comment, and the notice `spec-budget-<repo>-<pull>`
says that the specification has outgrown the budget. A prompt over the budget, of any kind, reaches Claude Code as a short message that tells
it to read `prompt.txt`.

A start that fails for good:

- **A worker on a new issue:** the claim is released and the issue goes back to Todo.
- **A fix round of a claim in review:** the claim stays in review. Requested changes stay
  requested, also when the owner's `/review` waits for the round, so the unchanged head is not
  reviewed. Once the cause is fixed, remove `changes-requested` from the issue and add it again. A
  round for failed checks is tried again by itself; a round for a conflict or a merge of the base
  is not retried on the same head.
- **A reviewer:** the review is tried again, then fails (`review-failed-<repo>-<n>`, which gives
  the reason).

`worker-start-<repo>-<n>` names the claim and why the start failed.

### The leader lease

Only one instance at a time runs the writers: the outbox, the poller, reconcile, the sweeps and
the dispatcher. That instance holds the leader lease (`coordinator.leader`). It renews the lease
every `renew`. When it stops renewing, another instance can take the lease after `ttl`. Every
transaction of the old leader is then refused. Every instance serves MCP.

On the status page, the **Leader lease** card shows Held or Not held, with the holder and the
expiry. "no leader" at the top means no instance is writing: GitHub is not polled, nothing is
written, and no claims are released. A graceful stop gives the lease up at once. After a crash,
the restarted process takes it when it expires. A lease that stays not held while the service
runs points at the database; the service's log says what failed.
