# Changelog

All notable changes for users of coordinator-core. Versions follow [semantic versioning](https://semver.org);
until 1.0, a minor version may change configuration or behaviour, and says so here.

## Unreleased

Upgrading: apply database migration 0055, and restart the runner with the new `coordinator`.
Sessions already running keep their old hooks.

- Dispatcher: set `merge_base` to `true` in a repository to update cleanly reviewed branches
  that fall behind without a conflict, even with landing off. The default is `false`. A round is
  requested only when the branch and the base have diverged, and the comment that announces it
  names no landing and says that the round starts when the dispatcher next runs.
- Fix rounds: a Claude worker whose turn ended while a background command still runs no longer
  holds its round back. A round that has pushed and answered every finding is judged after
  `coordinator.dispatcher.end_after`; otherwise the claim shows `Changes held`, naming the session,
  and the `worker-idle` notice names it after `idle_notice`, now also for fix rounds. Sessions show this state as `waiting`. Worker prompts warn against waits that cannot end.
- runner: [`coordinator build`](docs/guides/operations.md#running-a-build) started in a subfolder
  of the worktree now runs in that folder on the build host instead of locally. `--out` paths
  stay relative to the worktree's root. Update the build host's `coordinator` with the client:
  an older one leaves commands from a subfolder local, with the reason `version`.
- Prompts now ask workers merging the base to give the merge commit an explicit subject in
  the repository's commit format.

## v0.2.16

- runner: [builds on the offline host](docs/guides/operations.md#running-a-build) now use
  scanned, vendored copies of locked Cargo Git dependencies for the selected workspace.
  A `just` recipe checks all workspaces. Local fallback reports the failed step, manifest
  and fetch command without exposing source URLs.

## v0.2.15

Upgrading: apply database migration 0054.

- Budget: the [reference status line writer](docs/guides/budget-and-sessions.md#reference-status-line-writer)
  reports a usage drop within a window on the next poll. Matching redraws keep the reading
  fresh. An idle session repeating an older figure cannot undo the drop. The next poll that
  sees a provider's file missing clears its readings.
- runner: [`coordinator build`](docs/guides/operations.md#running-a-build) can run Go, Cargo and
  just commands on a configured build host after a credential scan, with local fallback.
- runner: with a build host configured, sessions receive the build command at startup. Worktree
  cleanup removes local and remote build folders, and the next build clears interrupted copies.

- review stage: `/review` is always answered, also on a loop at its round limit; one with open
  findings that never said it stopped gets one more round.
- review stage: a loop at its round limit whose head changed since the last review now stops for
  the owner (`review:stuck`, with the reason) instead of waiting silently.
- dispatcher: a `changes-requested` you put on comes off once its fix round pushed, also with a
  review finding unanswered. After a round that pushed nothing, a newer head is still reviewed.
- reviewers: arbitration, verification and review prompts say to keep temporary files and build
  output where the session's environment puts them, and the runner removes that private folder
  even when a test left it read-only.

## v0.2.14

- runner: a build through the shared sccache server no longer fails after a claim closes because a
  session had started the server and it kept the session's removed temporary folder. The sessions
  of a worktree now use a server of their own, which the runner stops when it removes the
  worktree; needs sccache 0.9.0 or newer ([sccache](docs/guides/operations.md#sccache)).

## v0.2.13

Upgrading: apply the database migrations (0053).

- runner: a worker session's temporary files, Go build cache and cargo target folder are in the
  private folder `.coordinator-worker` of its worktree, as a reviewer's are, and are removed with
  it when the claim closes. Each worktree's build starts with an empty cache
  ([worker sessions](docs/guides/operations.md#worker-sessions-temporary-files-and-build-output)).
- dispatcher: a fix round that was held (the dispatcher off, no budget or place) checks its cause
  again before it starts. No conflict round starts for a pull request that no longer conflicts, no
  round for the review stage's findings when none is open any more, and no checks round when the
  checks are green. The claim stays in review, and the status page and `/api/status` (`skipped`)
  say why ([fix rounds](docs/guides/handoffs-conflicts-checks.md#a-round-whose-cause-is-gone)).

## v0.2.12

Upgrading: apply the database migrations (0052).

- dispatcher: an urgent issue is no longer held back by the Touches of the claim paused for it
  (other issues still are, until that session is gone).
  Before, a paused claim with empty Touches (everything) could keep the urgent issue, and the
  repository, waiting. Routine work still waits for a paused claim until its session is gone.
  While urgent work waits for that session's place or budget, the status page and `/api/status`
  say so ([budget and sessions](docs/guides/budget-and-sessions.md)).
- dispatcher: a paused claim is resumed once the urgent issue is claimed and there is a place for
  it and its Touches are clear; it no longer waits for the urgent work to finish.
- intake: `submit_task` accepts a task with empty Touches and returns a `warning` that empty means
  everything.

## v0.2.11

Upgrading: no schema change. The deploy hold works once the service runs this version, so for
this upgrade itself `coordinator dispatcher off` is still all there is.

- dispatcher: `coordinator dispatcher hold -reason "…"` drains a deployment for a deploy: the runner
  is handed no new session, reviews included, until `coordinator go-live on` lifts the hold. The owner's
  pause (`dispatcher off`) is unchanged and still lets open pull requests be reviewed. The status
  page and `/api/status` (`dispatcher.hold`) show the hold, its reason and who set it, and the
  release procedure uses it ([operations](docs/guides/operations.md#turn-off)). `dispatcher status` counts
  the sessions running and the starts already at the runner, which a deploy waits for.
- reviews: on a loop that used all its rounds, `/review` grants one full round when the head has
  more than a merge of the base on the last reviewed one. Before, it announced a merge-only review
  and queued nothing. A comment says which kind was queued, and why
  ([disagreements and loops](docs/guides/disagreements-and-loops.md)).

## v0.2.10

Upgrading: no schema change; `coordinator migrate` has nothing to do. A new notice,
`checks-stalled-<owner>-<repo>-<issue>`, goes wherever the deployment routes its notices. To go
back, install the previous release; nothing else changes.

- checks: a check run with a conclusion and a completion time counts as finished, even when
  GitHub still shows it as `in_progress`, so the head is no longer held as pending. A head waiting
  for review whose checks look pending for 30 minutes while their check suites are completed is a
  notice to the owner
  ([review stage guide](docs/guides/review-stage.md#when-a-review-starts)).
- commands: `/urgent` right after `/ready` no longer makes the issue wait the grace: it leaves an
  approved move that is still on its way as it is. `/ready` on an issue already in Todo without
  an approval that counts now records one, and the issue skips the grace; before, it changed
  nothing ([picking up work](docs/guides/picking-up-work.md#order-prefers-and-urgent)).

## v0.2.9

Upgrading: no schema change; `coordinator migrate` has nothing to do. The runner now refuses to
start when `push_check.deny_list_file` is set and unreadable: check that file before restarting
it. To go back, install the previous release; nothing else changes.

- reviews: when every open blocking finding is answered and none is owed a change, a pushed head
  goes to review instead of a fix round with nothing to change, also after a `/spec` that
  reopened a finding which a `/drop` then settled. `/review` on the pull request or its issue
  releases a review still held this way
  ([review stage guide](docs/guides/review-stage.md#how-answered-findings-are-verified)).
- runner: `coordinator runner` refuses to start when `push_check.deny_list_file` is set and is
  missing, not a regular file or unreadable. Before, only a worker's push to a public repository
  showed it, by being refused.
- build host: new command `coordinator build-agent`, the host's side of the build host in
  [DESIGN](docs/DESIGN.md#build-host-design-not-built): one sandboxed job per run, within slots
  and a disk limit ([operations guide](docs/guides/operations.md#the-build-agent)). Nothing calls
  it yet.
- releases: GitHub releases are published by the release workflow, once CI and the leak checks
  pass on the pushed tag. A run for a tag that already has a release succeeds when its notes are
  the tag's CHANGELOG section, and fails when they differ; it never edits the release.
- repository: build output (`target*/`, `node_modules/`, `*.o`, `*.rlib`, `*.rmeta`) is ignored
  at any level, and CI fails when git tracks it or a file larger than 5 MB (`just tracked-files`).

## v0.2.8

Upgrading: no schema change; `coordinator migrate` has nothing to do. To go back, install the
previous release; nothing else changes.

- reviews: a `/drop` or `/uphold` (or an arbiter's decision) that leaves no blocking finding open
  while a fix or conflict round is running now withdraws the review's `changes-requested` at once.
  Before, the request could stay and start a further fix round for a settled finding. The running
  round is left to end; `review:clean` then comes from the review of the head.

## v0.2.7

Upgrading: the database schema goes from 50 to 51 (`coordinator migrate`). Migration 0051 adds
`claims.fix_owed`. The previous release does not start against schema 51. To go back, stop the
coordinator and, as the database's owner, run this in one transaction, then start the previous
release:

```sql
begin;
alter table claims drop column fix_owed;
delete from schema_migrations where version = 51;
commit;
```

- dispatcher: changes a review requested get their fix round also when the `changes-requested`
  label was put on before an earlier round's end was recorded; before, no round started and
  nothing said why. A label left on after a round for the request has ended still starts nothing.
  See "When a fix round starts" in the review-stage guide.
- status: a claim whose requested changes wait for something other than a place says what for
  (`held` in `/api/status`, `Changes held` on the page).

## v0.2.6

Upgrading: no schema change; `coordinator migrate` has nothing to do. The runner now checks a
worker's push to a public repository before it leaves the machine, so the runner's machine needs
Python 3, and `push_check` in the runner's file sets its options (all have defaults). The new
`build_host` section is optional and unused. To go back, install the previous release; nothing
else changes.

- runner: a worker's push to a public repository is checked on the machine before it leaves it, as
  is `handoff-push`: added build output, files over 5 MiB and anything the leak scan refuses are
  refused by name. The runner's machine needs Python 3 for it. Options: `push_check` in the
  runner's file.
- runner: the push check's built-in `target*` and `node_modules` match an added path's folders
  only, and `*.o`, `*.rlib` and `*.rmeta` its file name only, so a source file such as `target.rs`
  is no longer refused. Patterns of `push_check.build_output` still match any part.
- review: `/spec reviewer: <text>` is a note to the reviewer alone; workers are not given it, and
  their prompts say that lines addressed to the reviewer are not for them.
- config: the runner's file takes an optional `build_host` section (the account and address, the
  port, which defaults to 22, two identity files, the known-hosts file, and two time limits). It is
  checked when the runner starts and refused with its reason when invalid; absent, nothing changes.
  Nothing uses it yet.
- runner: `runner.Sandboxed` takes the folders for `GOCACHE` and `CARGO_TARGET_DIR` as arguments and
  makes them, with the worktree, the only places the sandbox writes. Empty arguments keep the
  output in memory as before, which is what reproducers use: their behaviour is unchanged.

## v0.2.5

Upgrading: the database schema goes from 48 to 50 (`coordinator migrate`). Migration 0050 adds
`claims.handoff_waiting`. Migration 0049 adds `issues.github_labels` (what GitHub shows, filled
from `labels`) and `issues.labels_read_at`; `issues.labels` is now the labels the coordinator
decides by. After the upgrade the poller reads the label history of each open issue once. The
previous release does not start against schema 50 (it refuses a newer schema). To go back, stop
the coordinator and, as the database's owner, run this in one transaction, in this order, then
start the previous release:

```sql
begin;
alter table claims drop column handoff_waiting;
delete from schema_migrations where version = 50;
update issues set labels = github_labels;
alter table issues drop column github_labels, drop column labels_read_at;
delete from schema_migrations where version = 49;
commit;
```

- tests: a composed test follows the changes-requested label through a review restart for both
  accounts: only the maintainer's label starts or cancels a round, the workers' account does neither.
- review: the review-stage guide says where a review's build output goes: the folders the runner
  sets for both providers, not a folder the reviewer picks under the system's temporary directory.
- handoff: a fix round's commit that changes `.github/workflows` is handed to a maintainer like a
  first round's: the claim keeps the commit, the pull request is told, the notice
  `worker-handoff-<repo>-<issue>` fires until the branch contains that commit, and `coordinator
  handoff-push` pushes it to the open pull request's branch. A maintainer's push of it ends a
  round that was abandoned as unpushed as pushed: `changes-requested` is removed and the review
  runs. See "In a fix round" in the hand-offs guide.
- labels: a label the workers' account (`worker`) added or removed is not acted on. `urgent`,
  `changes-requested`, `who:human-only`, `owner:` labels and the holds (`needs-template`,
  `possible-duplicate`, `blocked`) count only as the owner and the coordinator left them; a
  `blocked` the workers' account took off while a blocker is open is put back. See "Whose labels
  count" in the picking-up-work guide.
- runner: a session busy running a command or tool (its "to run in background" and "to interrupt"
  hints, or the status line below the input box) is no longer reported as held at a dialog, and
  the status line is never taken as a dialog's title.
- commands: every command line is answered. A command with extra words (`/drop 2 because ...`)
  is answered with what was wrong and not carried out, an unknown command on a pull request is
  answered too, and a `/spec` (also `/SPEC`) takes the lines after it up to a blank line, a
  command or a code block; a line that only starts with a slash is part of the text.

## v0.2.4

Upgrading: no new migration; the schema stays at 0048. Two new notices, `spec-budget-<repo>-<pull>`
and `worker-start-<repo>-<n>`, go wherever the deployment routes its notices.

- runner: a Claude Code session starts whatever the length of its prompt. The prompt goes through
  a file instead of tmux's command line, which refused long ones ("command too long").
- dispatcher: a prompt has a budget of 96 KiB, met in a fix prompt by leaving out review
  comments, never by cutting one. SPEC amendments and the latest review are always whole; when
  they pass the budget the session starts with them, and the new notice
  `spec-budget-<repo>-<pull>` says so.
- dispatcher: a fix round that never starts keeps its requested changes, also after the owner's
  `/review`, and no review starts on the unchanged head. A new notice, `worker-start-<repo>-<n>`,
  names the claim and why a worker session could not start.

## v0.2.3

Upgrading: no new migration; the schema stays at 0048.

- review: a late dispute decision no longer requests another fix for findings already answered.
  A fix round with every finding settled can proceed to review without a new commit; `/review`
  also refreshes a waiting round on the current head without increasing its round budget.
- review: a Claude reviewer's temporary files (Claude Code's own included), Go build cache and
  cargo target folder are in a private folder of its review worktree, removed with it, not under
  the system's temporary folder. A Codex reviewer's cargo target folder is there too.
- dispatcher: a claim waiting in review keeps holding its Touches, so an overlapping issue starts
  only once the pull request is merged or closed, or the claim is released. The status page names
  what a held issue waits for.
- blockers: an issue's blockers are the union of its "Blocked by" links and the issues its text's
  "Blocked by" line names, for claiming, `/ready`, splits and the unblock sweep. `blocked` is
  removed once all of them are closed, also when only the text names them, and never while one is
  open. Changed: the text now counts for issues made through `submit_task` too, so removing a link
  no longer frees such an issue while its text still names the open blocker.

## v0.2.2

Upgrading: run `coordinator migrate` before starting this version (migration 0048).

- review: a finding answered fixed and quoted again is checked on its own before it can stop the
  loop; `/review` on a stopped loop never waits for a new commit (an owed fix round comes first);
  `review-again` no longer reopens findings an earlier round closed as fixed; the `review-stuck`
  notice lists the open findings.

## v0.2.1

Upgrading: run `coordinator migrate` before starting this version (migrations 0046 and 0047).

- claims: a Status or owner label changed by a bot, an app or a board workflow no longer
  releases a claim, and neither does a change whose author the timeline does not show; a claim
  released that way whose pull request is still open is reopened.
- review: a clean verdict refused for missing test output now says what was missing and lists
  the accepted commands and outcome lines; when every session of a review ends on that refusal,
  the review loop stops for the owner (`review:stuck`), and `/review` reviews the head again.
- landing: update clean pull requests behind their base through a merge and an independent
  delta review before fast-forward landing; merge-only reviews preserve the review-round budget.

## v0.2.0

Upgrading: run `coordinator migrate` before starting this version (migrations 0041 to 0045).
Breaking: `submit_review` refuses a clean verdict on a change of code without `skipped`
(`[]` when no test was skipped); `review-gate` fails while a pull request's review loop is
stopped; `changes-requested` is removed when the fix session ends, not as soon as it pushes.
Fix sessions started before the upgrade do not receive amendments live. Landing stays off
unless a repository sets `land`, and then needs `notifier.alertmanager`.

- status: a lane per written repository (Queue with each issue's wait reason, Working,
  Review, Ready to land, Landed today), with each lane's worker and reviewer places and, in
  the header, the machine cap, the budget per provider and the dispatcher switch. Ready to
  land counts only for the head the merge gate was read on.
- land: a repository may set `land` to `merge` or `fast-forward` (with `identity` for the
  latter), and the leader lands a worker's pull request once the merge gate passes; the
  default, `off`, changes nothing. Landing goes through the outbox, checks the head
  atomically, and tells a person why a pull request was not landed.
- review-gate: a stopped review loop fails the gate.
- dispatch: `changes-requested` is removed when a fix session ends with a new head pushed and
  every open blocking finding answered; otherwise it stays and the claim and the status page
  say why.
- review: deliver SPEC amendments and their source links through fix-session heartbeats and
  restart prompts; record deliveries and show which preceded each answer in later reviews.
- review: a posted review names the tests skipped in it, as not passed, with each CI check run
  on the reviewed commit and its conclusion, calling CI successful only when a run succeeded and
  none failed; `submit_review` takes `skipped`, required (`[]` for none) for a clean verdict
  on a change of code.
- dispatch: repositories share machine places by a positive `weight` (default 1), with
  longest-waiting ties and idle shares available to other repositories. New work, resumes,
  fix rounds and reviews use the same admission policy; provider caps stay unchanged.

## v0.1.7

- dispatch: reviews and arbitrations have places of their own per repository, the repositories
  file's `reviewers` (1 per provider by default, 0 to 8), apart from `workers`: a repository held
  at 0 workers still has its pull requests reviewed. Reviews, and the reproducers that settle
  their disputes, also start while the dispatcher's run-time switch is off (with
  `coordinator.dispatcher.enabled`); the switch stops work sessions. Set `reviewers` to 0 to stop
  a repository's reviews.

## v0.1.6

- claims: an issue is not handed out while it is Size L, labelled `needs-template` or
  `possible-duplicate`, or, made by hand, answers the form's "Who" with "human only" in its text
  or names under "Blocked by" an issue not known to be closed (for an issue made through
  `submit_task`, the label and links it made still decide). Splits carry such blockers to the
  sub-issues, and `/ready` refuses an issue no agent would take.
- docs: the README's "How it works", and guides for operators in `docs/guides/` (logins and
  credentials, budget and sessions, picking up work, the review stage, disagreements and loops,
  hand-offs, conflicts and failed checks, commands and notices, operations, security model).
  The Quick start now says what GitHub needs (a user-owned board; a classic token with `repo`
  and `project`) and how to tell that the mirror works.
## v0.1.5

- go-live: `go-live on` runs the worker-token trial only in the written repositories that are not
  public, or in those named with `-trial-in owner/name,...`, and says which it skipped; with no
  repository left to try in, it refuses. Public repositories' rulesets are still checked.
## v0.1.4

- public repositories: a claim's owner label there is a neutral one (`owner:agent`, or
  `tracker.github.public_owner_label`) instead of `owner:<agent>`; it takes the place of an
  `/assign` label when the assigned agent claims the issue, and reconcile treats it as the
  claim's own. Without an open claim the neutral label counts as no owner. Upgrading: an open
  claim in a public repository made before goes on; reconcile adds the neutral label, and the old
  `owner:<agent>` label stays until a maintainer takes it off.
## v0.1.3

- dispatcher: a worker's pull request whose checks fail after its session ended is no longer
  left waiting. The same worker is resumed in its worktree with the failed checks (name, title,
  summary, link) in its prompt, at most twice per claim, after requested changes and conflicts;
  checks still failing after 30 minutes fire the notice `worker-checks-<repo>-<n>`. The status
  page shows "Checks red" and "Fixing checks". Migration 0040.

## v0.1.2

- `coordinator` reports the main module's version (for example `v0.1.2`) in its start log and to MCP
  clients when built with `go install` or `go tool` from a release, instead of `dev`. A version set
  with `-ldflags -X main.version=…` still wins.

## v0.1.1

- public repositories: `tracker.github.public` (or a repositories file's `public: true`) and
  `public_identity`. A worker's prompt there says that everything it writes is public, names
  `coordinator.dispatcher.rules.public`, and asks for the repository's pull request template
  without an agent line; its commits are made as the public identity, with Claude Code's
  attribution (co-author, generated-with and session link) off. Codex's own attribution is a
  setting of its workspace; the prompt tells it not to add any, and the leak checks refuse it.
  Reviews and arbitrations there get the public rules and a public-repository check.
- reviews: the reviewer's checklist adds a public-repository check (only in public
  repositories).
- leakscan: refuses Codex's "Generated with" line.
- comments in public repositories: the coordinator's own comments there (claims, releases,
  the hand-off, the token ceiling, failed starts, stalls, the answers to commands, the owner's
  edits, intake follow-ups and splits) and its posted reviews name no agent, provider, model or
  session, and show no error detail, private link or configured limit. The maintainer's hand-off
  pull request there has the pull request template's sections. Text the agents write
  themselves (findings, release reasons) is theirs: their prompts carry the public rules.
- handoff-push: no agent line in a public repository's pull request.
- docs: the README's configuration reference lists every option of the service's and the
  runner's file, with its type, default, meaning and an example; CI checks that it names every option and no other.
- config: the runner refuses a negative `proposer.timeout`, like its other durations.
- ci: after a force-push or on a new branch, the leak checks scan every commit reachable from the
  head instead of failing on a base the clone does not have; a git failure is named, not a traceback.

## v0.1.0

The first public release.

- A coordinator for AI coding agents working from GitHub issues: a mirror of the watched
  repositories' issues, pull requests and project board in Postgres; fenced, leased claims over
  MCP; every write to GitHub through an outbox, within a configured write scope.
- A runner that starts and watches worker sessions (Claude Code in tmux, Codex as app-server
  threads), with a budget gate on the providers' usage windows and a per-session token ceiling.
- A cross-model review stage for worker pull requests, with numbered findings, disputes settled
  by a reproducer or an arbiter, and a merge gate.
- Intake through MCP (`submit_task`) with duplicate detection; commands written as issue
  comments; notices through Alertmanager; a daily digest.
- A read-only status page, built into the program, restyled by `server.status_theme`.
