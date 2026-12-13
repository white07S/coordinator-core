# Commands and notices

You steer the coordinator with **commands** written as comments on GitHub, and it tells you what
needs you with **notices** sent to Alertmanager. This guide lists both, exactly as the program
knows them. The mechanisms are in [DESIGN.md §10](../DESIGN.md#10-talking-to-it) and
[§8](../DESIGN.md#8-budget-readings-gate-logins-sessions).

## Commands

### Who, where and how

- **Who.** Only comments by the owner count: the GitHub login in `tracker.github.board.login`,
  compared without case. Anyone else's comment, and the coordinator's own (they carry a hidden
  marker), is conversation.
- **Where.** On an issue of a watched repository, every command below. On a pull request, only
  the review stage's: `/uphold`, `/drop`, `/spec` and `/review`.
- **How.** A command is a line that holds only `/<command>` and at most one argument; a
  command with more on its line is answered, not done (`/drop 3`, never `/drop 3 <reason>`: the
  reason goes in a comment of its own). `/spec` takes its whole paragraph, up to a blank line or
  the next command. Lines in fenced code blocks, indented code and quotes are
  examples, not commands. A comment may hold several commands, but only one closing command
  (`/reject` or `/dup-of`).
- **Once.** Each comment is handled once, by its id. A command added by editing an old comment
  is not seen: write a new comment.
- **The answer.** Each comment gets one reply, a list with one line per command. A line such as
  `/approve now` is answered "takes nothing after it; not done", and an unknown `/word` is
  answered "not a command". An issue the coordinator has not mirrored yet is answered "try again
  in a minute".
- **Writes** go through the outbox like all others: in a repository outside the write scope,
  the reply and the effects are held, not sent ([Security model](security-model.md)).

### Commands on an issue

| Command | Effect | Not done (the reply says why) |
|---|---|---|
| `/approve` | Status Backlog → Todo. The grace for unassigned issues (`coordinator.claims.grace`) still applies. | the issue is closed, someone holds it, or it has a Status other than Backlog (no Status is fine) |
| `/ready` | Status Backlog → Todo with your recorded approval: an agent may take it in the next round, without the grace. On an issue already in Todo without an approval that counts, records one. Said again, nothing changes. | the issue is closed, held, labelled `who:human-only` or `needs-template`, would not be taken (Size L, `possible-duplicate`, or a hand-made issue's "human only" or open blocker in its text), or in a Status other than Backlog or Todo (no Status is fine) |
| `/reject` | Closes the issue as not planned, Status Done. An open claim without a pull request (working, or handed off) is closed and its session ended. | the claim is in review with a pull request: close the pull request first |
| `/assign claude` or `/assign codex` | Puts the label `owner:<agent>` of that provider's worker agent (`coordinator.dispatcher.workers.<provider>.agent`, else `claude` or `codex`) in place of any other `owner:` label; that agent takes it before unassigned work. | another provider's word; someone else holds it (`/release` first) |
| `/release` | Closes the open claim, ends its session, returns the issue to Todo. Works on a handed-off claim too. | no open claim; the claim is in review with a pull request |
| `/urgent` | Labels the issue `urgent`: it goes first, may use the budget up to the urgent limit, and a routine session is paused for it when every place is taken or that session's Touches are in its way (the paused claim never holds it back). With nobody on it and in Backlog (or no Status), also moves it to Todo; a move `/ready` approved that is still on its way is left as it is. | the issue is closed |
| `/split-ok` | Approves the drafted split of a size L issue: its sub-issues are created through intake, in Backlog, with the issue as parent. | no proposal; still being drafted; approved already; the issue is no longer one to split (open, L, nobody on it, not human-only) |
| `/dup-ok` | Removes `possible-duplicate`: the issue is not a duplicate. | never refused |
| `/dup-of #n` | Closes the issue as not planned with "Duplicate of #n". An open claim without a pull request is closed. | `#n` missing, the issue itself, or not an issue of this repository the coordinator knows; the claim is in review |

### Commands on a reviewed pull request (or its issue)

These act on the review stage's loop of the open worker pull request named, or of the issue's
claim. See [The review stage](review-stage.md).

| Command | Effect | Not done |
|---|---|---|
| `/uphold <n>` | Blocking finding F*n* is upheld. Final for this pull request, over any earlier decision. | no blocking finding F*n*; it is already fixed or dropped |
| `/drop <n>` | Blocking finding F*n* is dropped and never raised again. Final. | as `/uphold` |
| `/spec <text>` | Amends the issue's SPEC for this pull request: every later review reads it. Findings that waited for you are open again, for the worker to fix or dispute anew. A text starting `reviewer:` is a [note to the reviewer alone](disagreements-and-loops.md#your-commands). | no text on the line |
| `/review` | A stopped review loop, or one at its round limit with open findings, gets one more round. The current head, or a newer one, is reviewed. If a fix is owed (a finding the worker has not answered, or one upheld since), the worker is asked for it first (`changes-requested`) and the review follows the end of that fix round, pushed or not. | the loop is not stopped |

Extra words after `/uphold`, `/drop` or `/review` refuse the command: the reply says "not done" and
nothing changes. `/uphold` and `/drop` take the finding alone (`/drop 3`); put a reason in a comment
of its own. `/review` takes nothing, so `/review now` does not give a stopped loop another round.

### Related commands on the command line

| Command | What it does |
|---|---|
| `coordinator handoff-push <repo> <issue>` | pushes a handed-off commit as a maintainer and opens its pull request ([Hand-offs, conflicts and failed checks](handoffs-conflicts-checks.md)) |
| `coordinator review-gate <repo> <pull>` | read-only: whether a worker pull request may be merged |
| `coordinator review-again <repo> <pull> [all]` | sets the last review (or, with `all`, every review) aside and reviews again |
| `coordinator would-write [repo]` | the writes held outside the write scope |
| `coordinator go-live check` / `go-live on` | the preconditions; `on` also runs the worker-token trial and turns the dispatcher's switch on |
| `coordinator dispatcher off -reason "…"` / `dispatcher status` | stops new worker sessions at once (reviews go on); shows the switch, the deploy hold, and the sessions and starts a drain waits for |
| `coordinator dispatcher hold -reason "…"` | the deploy hold: no new session is handed to the runner, reviews included, until `go-live on` ([operations](operations.md#turn-off)) |
| `coordinator refactor-sweep [dry-run]` | files refactoring issues (with `coordinator.refactor_sweep.enabled`) |

## Notices

### How a notice reaches you

The boundary is the Go interface `notify.Notifier` (`Notify(ctx, Notice) error`); the program's
one implementation posts to Alertmanager's alerts API (`/api/v2/alerts`). Configure it with
`notifier.alertmanager` ([README, Configuration](../../README.md#configuration)):

- `url_env`: the environment variable holding the API's URL. A configured notifier whose
  variable is unset stops the start.
- `service`: the `service` label on every notice.
- `routes`: the `route` label for each kind: `budget` and `dispatch` are required, `auth` with
  `coordinator.auth`, `digest` with `coordinator.digest`.

Each notice is one alert with the labels `service`, `route`, `severity` (`info`, `warning` or
`critical`) and `incident`, and the annotations `title` and `body`. The body says what happened
and what to do. Route them in Alertmanager by the `route` label, for example:

```yaml
route:
  receiver: default
  routes:
    - matchers: ['service="coordinator"', 'route="workers"']
      receiver: on-call
```

Without `notifier.alertmanager` no notice is sent; the status page still shows the states they
are made from.

### How a notice lasts and ends

Each part (the dispatcher, the budget, the logins) posts every incident that is still firing
once a round, with an end 15 minutes ahead. Alertmanager announces it once and repeats it on its
own rhythm. When the condition stops, the incident is posted with the present time as its end,
which resolves it. If Alertmanager is down, the notice is posted again next round. After a
restart of the coordinator, an incident no longer posted ends by itself within 15 minutes. A
change of severity or route ends the old alert and starts a new one. Notices are not stored.

The daily digest is the exception: it is sent once a day and ends an hour later.

### Every notice

`<repo>` is `owner/name` with the `/` replaced by `-` (`acme-shop`); `<issue>` is an issue
number; `<provider>` is `claude` or `codex`.

**Route `dispatch`** (the dispatcher; all `warning`):

| Incident | Fires when | What to do |
|---|---|---|
| `worker-paused-<provider>` | a worker start of that provider failed, or its session died within 2 minutes of starting, in the last 30 minutes: no new session of it starts until then | read the runner's log (a token file, the login, a checkout Claude Code does not trust yet, the tool) |
| `runner-down` | the dispatcher is on and the runner has not synced for 5 minutes | start the runner (the user unit `coordinator-runner` in the examples) |
| `worker-token-expiry` | the workers' GitHub token, as the runner last read it, expires within 14 days or has expired | put a new token of the machine user in the runner's `github_token_file` (0600) and restart the runner |
| `owner-token-expiry` | the date `owner_token_expires` of the repositories file is within 14 days or past | renew that token and set its new date in the repositories file |
| `worker-handoff-<repo>-<issue>` | a worker's commit changes `.github/workflows/` and waits for a maintainer; until the pull request is open | `coordinator handoff-push <repo> <issue>` ([guide](handoffs-conflicts-checks.md#the-workflow-file-hand-off)) |
| `worker-conflict-<repo>-<issue>` | the claim's pull request has conflicted with its base for 30 minutes and no round is running | resolve it on the branch by hand, or close the pull request |
| `worker-checks-<repo>-<issue>` | the pull request's checks have failed for 30 minutes and no round is running (the dispatcher off, no budget, or its 2 rounds used) | fix them on the branch, rerun a flaky check, or close the pull request |
| `worker-silent-<repo>-<issue>` | a session the dispatcher started has shown no activity in the 5 minutes since its start | attach to its pane (the command is in the body) or open its Codex thread; answer the question or end the session |
| `worker-dialog-<repo>-<issue>` | a Claude Code worker is held at a dialog, at once; after a start that met one, for 30 minutes or until a later start | answer the dialog yourself (the runner never does), or end the session; for a start, run Claude Code once in that checkout and answer it |
| `reviewer-dialog-<repo>-<pull>` | the same for a reviewer; the number is the pull request's | as above |
| `worker-idle-<repo>-<issue>` | for `coordinator.dispatcher.idle_notice` (30 minutes): a working session with no pull request, or a fix round's session, has been idle; or any session's turn has ended and it still [waits on background work](handoffs-conflicts-checks.md#a-session-that-stays-after-its-turn) | open its remote-control session (named in the body) and answer it or stop the background work, or end the session (`/release` for an issue with no pull request) |
| `review-waiting-<repo>-<issue>` | the dispatcher is on and a review or arbitration has waited 30 minutes for the other provider (no budget, a failed login, no free place) | nothing, if that will pass; else free a place or fix the login |
| `review-failed-<repo>-<issue>` | the latest independent review of the claim's pull request failed; nothing is posted and the merge gate stays closed | push again to queue a new review, `coordinator review-again`, or review it by hand |
| `review-stuck-<repo>-<issue>` | the review loop stopped for the owner (repetition, oscillation, no progress, rounds used up, or a new head after the last round) | decide each finding with `/uphold n`, `/drop n` or `/spec <text>`, then `/review` |

**Route `budget`** (with `coordinator.budget`; checked every minute):

| Incident | Severity | Fires when | What to do |
|---|---|---|---|
| `budget-<provider>` | `warning` at the routine limit, `critical` at the urgent limit | a known usage window is at or above the limit: no routine (or no) new claims for that provider | wait for the window to reset; running sessions finish |
| `budget-unknown-<provider>` | `warning` | with `warn_unknown_after` set, no reading of any window for that long: the provider is limited to one session at a time | fix whatever writes the readings into `usage.dir` |

**Route `auth`** (with `coordinator.auth`; checked every minute):

| Incident | Severity | Fires when | What to do |
|---|---|---|---|
| `auth-expiry-<provider>` | `warning` | the login on the runner's machine expires within `coordinator.auth.warn_before`, or has expired; lasts until it is renewed | as the runner's user: `claude auth login` or `codex login` |
| `auth-unchecked-<provider>` | `warning` | no recent login check (`auth/<provider>.json` in `usage.dir` missing or older than `stale_after`) | restart the deployment's login checker |
| `auth-failed-<provider>` | `critical` | the login has expired, or two recent checks say it does not work; with a `coordinator.budget` naming the provider, no new claims for it; running sessions go on | log in again, as above |

**Route `digest`** (with `coordinator.digest`):

| Incident | Severity | Sent | Content |
|---|---|---|---|
| `daily-digest` | `info` | once a day from `coordinator.digest.at` (UTC); ends an hour later | what merged in 24 hours, open issues labelled `blocked`, stale claims and idle sessions, tokens by provider and model, each window's latest reading |

### What sends no notice

A write the outbox could not deliver for good becomes `dead` and blocks the later writes of its
issue. It is not a notice: the status page shows it ("N writes failed", with the last five
errors), the audit log has a `write.dead` entry, and the log an error. Look at the status page
when you set up alerting for the rest.
