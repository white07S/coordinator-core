# coordinator: design

Status: v1. The contract every change is checked against: a pull request
that changes a mechanism here changes this file in the same pull request. What the coordinator
does is in the README; this file says how it stays correct while several actors change the same
state at once. It relies on facts about GitHub, Claude Code, Codex and the usage readings that
were checked by hand.

## The actors, and what they can do

| Actor | Changes | Can it be stopped from writing? |
|---|---|---|
| The coordinator (one instance in v1; a second later) | Postgres; GitHub through the outbox | By the leader lease (below) |
| Worker sessions (Claude, Codex) | Their branch, their PR (push, PR comments); the coordinator through MCP | MCP calls: by the fencing token. Git and PRs: only by ending the session |
| Sessions the owner starts by hand | The coordinator through MCP (and the owner's own `gh`) | By the fencing token |
| The owner (browser, phone) | Anything on GitHub: labels, Status, links, text, merges, comments | No, and never meant to be |
| GitHub's project automations | Status (Done on close or merge), auto-add of items | No |
| The Postgres writer moving | Refuses commits for about a minute; asynchronous replication can lose the last seconds of acknowledged commits | No |

The coordinator and the owner act on GitHub as the owner's account, and worker sessions as a
machine user with Write only (they cannot merge); labels and comments are trusted whoever puts
them, so the author of a label event or a comment says little about who made it. The coordinator therefore recognises its own
writes by what it recorded, and its own comments by a marker, never by the author.

GitHub is eventually consistent: a read just after a write may not show it (seen with the
board's order), and there is no compare-and-set. Every mechanism below assumes both.

## 1. State and authority

**One owner per piece of state.**

| State | Authority | The other side holds |
|---|---|---|
| Issue title, body, form fields, open/closed | GitHub | a mirror |
| "Blocked by" links, sub-issues | GitHub | a mirror (the dependency graph) |
| PRs, reviews, merges | GitHub | a mirror |
| Board position (the owner's order) | GitHub | a mirror |
| Claims, sessions, leases, fencing tokens | Postgres | labels and Status as their mirror |
| Budget readings and the ledger | Postgres | nothing |
| Processed comments and events | Postgres | nothing |
| Outbox (writes owed to GitHub) | Postgres | nothing |

The mirror is a cache: it can be dropped and rebuilt from GitHub at any time. A mirror row
is only ever replaced by a reading with an equal or later GitHub `updated_at`, so a stale read
from an eventually consistent replica can never move the mirror backwards.
*Test:* `TestMirrorIgnoresOlderReading`: apply a reading, then an older one; the mirror keeps the
newer.

The exception is a GitHub collection with **no change timestamp**: the live test confirmed
that adding a "Blocked by" link does not change the issue's `updated_at`. The poller reads the
complete dependency lists of **open issues only**, in bulk through GraphQL (100 issues per
page). A nested list over 100 falls back to paginated REST. It replaces those lists together
under `graph_lock`, retaining closed blockers of open issues and discarding closed issues’
own lists. It never uses an issue watermark to skip dependency reads. There is no upstream version with which to reject an older
adjacency list; a lagging list can temporarily restore an old edge, and the next fresh reading
converges it. Neither local time nor the HTTP Date header is a content revision.

**Fields both sides write, and who wins.** The coordinator computes a *desired* value for each
mirrored field from its own state and compares it with the *observed* value in the mirror.

| Field | Desired value comes from | If the owner changed it on GitHub |
|---|---|---|
| `owner:<agent>` label | the open claim | The owner wins, and it means something: label removed while a claim is open → **release** the claim (brief's decision); changed to another `owner:<agent>` → release, then that agent is preferred for the next claim; changed to `owner:me` → release, the issue is the owner's; added to an unclaimed issue → an assignment (it orders `claim_next`), not a claim |
| Status | the claim (In Progress), the open claim's own PR (In Review), the issue closed (Done, by GitHub's own rule) | The owner wins: moved out of In Progress/In Review by hand → release the claim and end its session; moved to Todo or Backlog with no claim → nothing to do. Backlog ↔ Todo is only ever the owner's (and intake's at creation) |
| `blocked` | the issue's blockers: its "Blocked by" links and its text's "Blocked by" line (GitHub), one rule (`IssueBlockersSQL`) for the claimer, splits, the sweeps and reconcile | The blockers win: the label is derived (added for an open link; removed only when every blocker of either source is closed). Removed by hand while a blocker is open → added again, with one comment per (issue, set of open blockers) saying which blocker and that removing the link is the way to unblock |
| `changes-requested` | set only by the owner; removed by the coordinator when the fix session it started has ended with its fix pushed (a commit made after it started is the branch's head, §9) and no open blocking finding waiting for an answer, or when the review round ends: the claim's PR is merged or closed (whatever the claim's state looked like locally), or a claim in review ends by any path, the owner's edit included. A working claim that ends without a PR leaves it: then it is the owner's, waiting for a review | The owner wins; PR reviews do not set it |
| `who:human-only`, `type:*`, `urgent`, `possible-duplicate`, `needs-template` | the owner (and intake at creation) | The owner wins; the coordinator only reads them, except the two sweep labels it adds once. `who:human-only`, `possible-duplicate` and `needs-template` keep an issue from being claimed; so do Size L, in an issue made by hand (no intake row) its own "Who: human only", and any blocker not known to be closed (`claim_next`, `HumanOnlySQL`, `OpenBlockersSQL`; `/ready` refuses what they hold, `HeldByForm`) |

In a public repository (`tracker.github.public`) a claim's label is a neutral one instead
(`owner:agent`, or `tracker.github.public_owner_label`), so the issue does not name the agent;
`claims.Service.OwnerLabel` decides. For an open claim it is the claim's label as above: kept in
step, its removal releases the claim, another agent's label put on is a reassignment. A claim
there takes off the agent's own label, which `/assign` may have put on, so the issue keeps one
owner label; until that removal is delivered and mirrored the issue shows both, so the claiming
agent's own label never counts as another owner on its public claim. Without an open claim the
neutral label is nobody's: `claim_next` ignores it (an owner's edit that ends a claim may leave it
behind), and no agent that `/assign` or the dispatcher gives work to may be named so that it is
its own label (checked at start); an agent registered by hand under such a name could not be
assigned work.
`/assign` still puts the agent's own label on: the maintainer's explicit request.

**Writes to these fields converge; they do not replay.** An outbox row for a label or Status
means "make field F of issue I equal this value", and only the newest row of a field is sent:
just before sending, the worker finishes without a write any row that a newer row of the same
field of the same issue supersedes (the newer row carries the newer desired value). Each row is
keyed by `(issue, field, generation)`, where `generation` is a per-issue counter raised by every
state change that touches the field, so a later change gets a new row and the unique key never
swallows a repair. (Skipping a write the mirror already shows comes with the mirror.)

**Telling the owner's change from the coordinator's own lag.** For every field write it confirms
(a 2xx, or an unknown outcome resolved by reading), the coordinator records `written_value` and
`written_at`, where `written_at` is the GitHub `Date` header of that reply (GitHub's clock, so it
compares with GitHub's timestamps). Reconcile only looks at a field when observed ≠ desired, and:

0. An outbox row for **that field** of that issue is pending or in flight (including one with an
   unknown outcome): skip the field. Our own write is still on its way; nothing is concluded from
   its absence. A `dead` row does not stop reconcile: it already raised a notice that needs the
   owner, and the owner's own edits on the issue are still honoured.
1. Otherwise it reads the field's last change on GitHub (the timeline's last
   `labeled`/`unlabeled` event for that label; the Status value's `updatedAt`). If that change is
   at or before `written_at`, the mirror is older than our write: lag. Look again next period;
   if it persists past `settle_timeout` (10 min), enqueue a repair (a new generation), which sends
   the current desired value.
2. Only **positive evidence** counts as someone else's change: a last change on GitHub strictly
   later than our last confirmed write of that field. Then the authority rule in the table above
   becomes a state change in Postgres; afterwards desired = observed, so nothing is written back.
   A field of a closed claim that the coordinator never wrote is not its own: left alone. A
   claimed issue's field with no confirmed write (a record lost on a failover) is never taken for
   the owner's edit: there is no evidence; it is repaired once the claim is older than the settle
   time. And when GitHub shows exactly our last write but our state wants another value with
   nothing queued, a write is missing: it is sent at once.

As built (`internal/reconcile`): the owner removing the agent's label, putting another owner
label on, or moving Status out of In Progress/In Review releases the claim and ends its session
(`claims.CloseForEvent`, reason `owner-edit`). Reconcile looks only at the watched repositories.
`blocked` is split with the sweep: reconcile adds it when an open (or unknown) blocker exists,
with one comment per set of open blockers if someone had taken it off, and removes it only when no
link is left and the label was the coordinator's (an owner's `blocked` without a link stays); the
removal on a blocker's closure, with its "Unblocked by" comment, is the sweep's. A release the
owner caused gives nothing back on GitHub (the owner's label and Status stand; on a reassignment
only the agent's own label is taken off). Status is reconciled only for an issue on the board, and
Only a person's change is the owner's edit. The issue's timeline says who made a label or Status
change (a Status change by its project's status event). A bot's, an app's or a board workflow's
change is repaired; In Review on a working claim is left alone, since opening the claim's pull
request moves it there before the claim is seen in review. While the timeline does not show who
made a change, nothing is done. A working claim closed as `owner-edit` whose branch has an open
pull request was released by mistake when, since the coordinator's own writes, no person touched
its owner label or Status, the label is still the only owner and a workflow set In Review last: it
is reopened in review, with a comment, however long ago it was released.

Done (GitHub's automation on close) is never taken for the owner's edit. Every decision is checked
again under the claim's lock and the issue's lock against the state it was made on; durations
(the settle time) are measured with `field_writes.confirmed_at`, the database's clock.

Accepted edge: a field write queued before the owner edits that field, and delivered after, still
goes out (it is the coordinator's own earlier state change, sent in order) and covers the owner's
edit; the window is the outbox's delay, normally seconds. Skipping it would need a GitHub read
before every field write.

The detailed read happens only for fields that differ, so it costs a few calls a period, not one
per issue. Accepted edges, both logged: an owner's change in the same second as ours counts as lag
(GitHub's timestamps are in seconds) and is undone by the repair; and after a failover that lost
our record of a confirmed write, a redelivered write can undo an owner's edit made in those
seconds (section 5).

**Cases the table does not settle:**
- The owner sets In Progress on an unclaimed issue: the owner's; no claim, nothing written back.
- Two `owner:*` labels on one issue: with a claim open, the label added later than our write is
  the owner's, so the claim is released and that label stands; with no claim, nothing is
  assigned, and one comment asks the owner to keep one.
- After a claim ends: by the coordinator (released, expired, stalled) its `owner:<agent>` label
  is removed and Status set to Todo; by the owner's own edit, the owner's labels stay as they are.

**No ping-pong.** The coordinator writes a field only (a) as the effect of its own state change,
(b) in rule 1 to repair its own unconfirmed write, or (c) for `blocked`, whose truth is the links.
It never writes back a value someone set later than its last confirmed write, except `blocked`,
and there the owner's action is not repeated automatically, so the loop ends after one write and
one comment.
*Tests:* `TestReconcileOwnerRemovesOwnerLabelReleases`, `TestReconcileLagIsNotAnEdit`,
`TestReconcilePendingRowIsNotAnEdit` (a claim's label row held back by a secondary-limit pause;
reconcile runs; the claim stays open), `TestReconcileRepairsLostWrite` (the repair is a new row and
is delivered), `TestReconcileBlockedLabelRestoredOnce`, `TestReconcileConverges` (randomised: owner
edits, coordinator writes and stale reads interleaved on the fake GitHub; within
`settle_timeout` plus one reconcile period after the last edit, labels and Status equal the
desired values, and the number of coordinator writes is bounded).

**Time comes from the database.** Leases, heartbeats, grace periods, timeouts and "30 minutes since
its Status changed" are compared with `now()` inside the transaction that decides, never with a
process clock. A process uses its own monotonic clock only for durations inside itself (an HTTP
timeout, a sleep). GitHub's timestamps are compared with GitHub's (above), with one exception where minutes of
skew do not matter: "unassigned for 30 minutes since its Status changed" compares the Status value's
`updatedAt` with `now()`. After a failover `now()` comes from the other member's clock; all
members keep time with NTP, and the lease and grace periods (minutes) are far above any skew.
*Test:* `TestLeaseUsesDatabaseTime`: the test shifts the process clock (an injected clock that
the store must not use) and the lease outcome does not change; a lint test fails if store code
calls `time.Now`.

## 2. Claims, fencing and leases

**A claim is a row.** `claims(id uuid, repo, issue, agent, session_id, state, fence bigint,
lease_until, opened_at, closed_at, close_reason)`, with a unique partial index on `(repo, issue) WHERE
closed_at IS NULL`: at most one open claim per issue. A second partial unique index on
`(session_id) WHERE closed_at IS NULL` keeps one open claim per session.

**`claim_next` relies on the unique index**, not on row locks over the mirror. In one READ
COMMITTED transaction it selects the eligible candidates in order and tries
`INSERT … ON CONFLICT DO NOTHING RETURNING id` on each until one insert returns a row. A loser of
the race sees zero rows and tries the next candidate. The budget gate for the provider is
decided in the same transaction under `SELECT … FROM providers WHERE name = $1 FOR UPDATE`, so two
concurrent claims cannot both pass a gate meant for one ("only one Claude session until a fresh
reading").
*Test:* `TestClaimNextConcurrent`: 64 goroutines call `claim_next` against the test database
over 20 eligible issues; every issue is returned at most once, and every call either gets an
issue or "nothing eligible". `TestBudgetGateSerialised`: with an unknown Claude reading, 16
concurrent claims start exactly one Claude session.

**Every MCP call that changes something carries a request id**, a uuid chosen by the caller
before the first attempt and reused on every retry (heartbeats excepted: they are idempotent and
would only grow the table). `requests(request_id primary key, session_id, result)` stores the
call's result, in the same transaction as its effect, with a plain `INSERT` (no `ON CONFLICT`), so
that of two concurrent attempts the second fails on the key, retries, and finds the stored result.
A call first looks up its request id: if found, it returns the stored result and does nothing
else. This settles an unknown outcome at
`COMMIT` (section 5): the retry of a `claim_next` whose first attempt committed returns that same
claim, instead of claiming a second issue or answering "nothing eligible"; the retry of a release
that committed returns "released", not "refused".
*Tests:* `TestClaimNextRetryAfterUnknownCommit`, `TestReleaseRetryAfterUnknownCommit` (the commit
succeeds, the reply is lost, the retry returns the first result and the database shows one claim).

A session the owner started by hand calls `claim_next` without a session id; the call registers
a session for its agent (`started_by = owner`) in the same transaction. Sessions the dispatcher
starts pass the id it recorded (§6). The budget gate (§8) takes the provider row's lock in the
same transaction.

**Fencing token.** Every time a session is attached to a claim (the first session, or a new one
after changes requested), the claim gets `fence = nextval('fence_seq')`. The session receives
`(claim_id, fence)` and presents both on every later action: heartbeat, status change, end,
PR link, ready-for-review. Each action is a conditional update in the same transaction as its
effects:

```sql
UPDATE claims SET lease_until = now() + $lease
 WHERE id = $claim AND fence = $fence AND closed_at IS NULL AND lease_until > now()
RETURNING …
```

Zero rows → the action is refused with "released" and nothing else in the transaction happens.
The claim id is part of the token because replication is asynchronous: after a failover that
lost the last seconds, the sequence can hand out a number again, but never with the same claim
id.
*Tests:* `TestStaleFenceRefused` (session A claims, is released, B claims; every action of A is
refused and changes nothing, including no outbox row); `TestFenceSurvivesSequenceReuse` (a new
claim with a reused fence number but another id refuses the old token).

**Leases expire by database time.** `lease_until` is renewed by the session's MCP heartbeat
(every 5 min) and, for sessions the dispatcher started, by the dispatcher while it sees the
process (lease 15 min); the dispatcher presents the session's `(claim_id, fence)` like the session
itself. Its renewal differs in one point: it needs only `closed_at IS NULL` and the matching
fence, not an unexpired lease, because the dispatcher has just seen the process alive. That does
not resurrect anything (the claim was never closed) and it is what keeps live work after an outage
longer than the lease (section 6, start step 3). Only the leader runs it. A heartbeat after `lease_until` is refused, never resurrects the claim:
the sweep closes expired claims (`close_reason = 'expired'`) in a transaction that also enqueues
the label and Status writes. Liveness (the lease) and progress are separate: the stalled sweep
releases a claim with no branch-tip change or non-coordinator conversation comment for 24 h,
even while its lease is renewed.
A claim in state `review` (PR open) has no lease. It retains `session_id`; the dispatcher ends the session.
*Tests:* `TestLateHeartbeatRefused`, `TestExpiredLeaseReleasedOnce` (two sweeps racing close it
once and enqueue its writes once).

`internal/releasesweep.Sweep` runs on the leader after startup session reconciliation; its
caller supplies the repository scope and renews leadership, as for the poller. `Run` defaults
to one round per minute; `StallAfter` defaults to 24 h. Every transaction begins with
`Lease.Guard`. A round snapshots open **working** claims, reads each branch outside any
transaction, then locks and rechecks each claim before deciding. Review claims are excluded.
Expired leases close with reason `expired` and mark a session still `starting` or `running` dead
(a `failed`, `ended` or `dead` session keeps its state and reason); dispatcher-reported dead
sessions close with `dead`; inactive claims close with `stalled` and end the session. The
shared `claims.CloseForEvent` enqueues the release's owner-label removal, Status Todo and
comment. The claim's conditional close and lock prevent duplicate writes even when sweeps or
a worker's release race. Stopping the process remains the dispatcher's job.

Progress is a change of the claim's branch tip or a non-coordinator conversation comment on
its issue or a PR with its branch **in the claim's repository** (a fork's PR whose branch has the
same name is not the claim's work; `pull_requests.head_repo`). PR `updated_at` and review lifecycle events are not progress:
the coordinator's own PR writes must not keep a claim alive. The poller mirrors PRs before
comments so a first-seen PR's conversation can be matched. PR comments record progress without
dispatching issue commands. Comment revisions advance `claims.last_activity_at` in the event
transaction, including baselines and already-handled IDs; coordinator-marked comments are
excluded. A failed issue command rolls back progress with its inbox entry.

The sweep reads the branch tip SHA and **committer** date with one conditional GET per working
claim with a branch, using the GitHub client's ETag/body cache. `claims.branch_tip_sha` records
the last successful observation (NULL before the first, empty for a missing branch). The first
observation uses the commit date; a change to a non-empty tip between observations also counts
database `now()` as progress, including an old commit pushed late and a first push after the
branch was missing. A deleted branch (the tip becomes empty) is not progress. Commit dates are clamped to
`least(commit_at, now() + 5 minutes)` only on a new observation. An unchanged future-dated tip
is not re-clamped each round, so it cannot continually move the deadline. A missing branch
(404) supplies no commit. Other branch read failures defer stalled release, but not expiry/death.

A stalled release also waits for a fresh repository poll: all three core cursors (`issues`,
`comments`, `pulls`) must exist and have `updated_at` within twice the poll interval. The sweep and
the poller take the interval from the same setting (`tracker.github.poll_interval`, 45 s). This
bounds what the sweep may not have seen, but does not close it: a comment made within about two
poll intervals (~90 s) before a stall decision may not be mirrored yet, and the claim is released
24 hours after its last progress the sweep knows of. The
check runs again in the deciding transaction, so an absent, lagging or failing comment poll
cannot be mistaken for inactivity. Lease expiry and dispatcher-reported death do not wait for
poll freshness. A session in `failed` waits for its lease to expire (at most 15 minutes); an
already-dead session retains the dispatcher's `end_reason` and `ended_at` after lease expiry.

The inactivity age uses database `now()` with five minutes of clock-skew grace (24 h + 5 min
by default); lease expiry has none. GitHub events arriving after the deciding transaction
cannot rescue an already closed claim.
Migration 0008 adds the observed branch tip SHA. Runtime loop composition and startup
reconciliation remain with the
service/dispatcher integration; this package exposes `Run` and `Sweep` without starting them
from the MCP-only server.

**What fencing does not cover.** A worker pushes and opens PRs with its own token, straight to
GitHub. A released session that keeps running could still push. The dispatcher kills a session
whose claim is closed (section 6), and the PR flow accepts a PR for an issue only from the open
claim's branch in the same repository (head repository equals base repository). A PR from a
wrong branch gets a comment **on the PR**, where its author reads it, and is left to the owner.
Branches are unique per claim: create `<n>-<slug>-f<fence>-<id12>` (the claim's fence and 12 hex characters, 48 bits, of its id: after a lossy failover hands a fence number out again, two claims of one issue would also need ids agreeing in 48 random bits);
keep that branch for later review rounds of the same claim. A released session's old branch
cannot link to a new claim of the same issue, even with an identical title.
*Tests:* `TestPRFromStaleBranchNotLinked`, `TestForkPRWithSameBranchNotLinked`.

**PR flow.** `prflow.Register` registers three lifecycle handlers and the poller's
`IssuesMirrored` and `PullMirrored` observers; service loop startup is the program's. Handlers call
transaction-scoped claim methods: the event is the actor, so no worker fence is required, but
the open claim, head repository, branch and linked PR are checked under a row lock. A transaction
advisory lock per issue serialises PR handlers. `claim_next` takes the same lock with
`pg_try_advisory_xact_lock` and skips busy candidates, avoiding reversed session/issue lock waits.
No pending-Status guard is needed: PRs without claims never write Status.

Closing references accept Close/Closes/Closed, Fix/Fixes/Fixed, Resolve/Resolves/Resolved,
case-insensitively, with `#n`, `owner/repo#n`, or a GitHub issue URL in the same repository.
Fenced code, inline code and `>` quoted lines do not count. Each referenced issue is handled
in number order. No closing reference means no new link. A matching working claim becomes
`review`, loses its lease, retains its session/agent/branch, and records `pull_number`
(migration 0007); Status becomes In Review. Each accepted **open** PR mirror snapshot retries
linking, so adding `Closes #n` to a description after opening works. The `state='working'`
guard makes repeated snapshots idempotent. The recorded association survives description edits.
A different branch gets one comment on the PR conversation and leaves the claim and issue alone.
A PR without an open claim is left alone, including Status; GitHub's board automation does Done
on merge for the owner's PRs.

Migration 0007 also adds `claims.changes_requested`. The issue-mirror observer updates it from
the owner's `changes-requested` label only on open review claims, including clearing it when
the label goes. Rejected older snapshots never reach the observer; repeated snapshots do nothing.
PR reviews, including CHANGES_REQUESTED, are ignored for this signal and the flow never adds
the label. The flag does not start a session: the dispatcher resumes the same agent and branch with a new
fence. Labels on working claims do not request a resume; an already-present label is read when
the claim first enters review.

A matching merge closes either a working or review claim with reason `merged`, clears its lease
and request flag, removes `changes-requested`, and enqueues Status Done even when GitHub already
did so. It inserts one `audit_log` row with actor `pr-flow`, action
`worktree.cleanup_requested`, and detail keys `claim_id`, `session_id`, `worktree`, `pull_number`,
`cause`. The session id/worktree may be null. It clears `sessions.repo/issue` just like release.
The dispatcher consumes this intent, ends the session, and removes its worktree; the PR
handler does not end the session. A matching unmerged close uses the same release helper as MCP:
closes with reason `released`, removes the agent's owner label and `changes-requested`, returns
Status to Todo and comments on the issue. Wrong-branch or fork terminal events cannot release
or close another claim. Terminal states first observed without an opened event are handled too.
All state, audit records and outbox rows commit with the inbox event or accepted mirror snapshot.

Lifecycle event delivery remains once per kind per PR. The open-snapshot observer is independent
of event delivery; closed claims cannot return to review. Tests cover stale/fork branches,
edited closing references, unclaimed PRs, label appearance/removal, ignored reviews, merge after
requested changes, lock contention, transaction rollback and duplicate delivery.
`TestPREventHandledOnce` asserts the number of outbox rows as well as final board state.

### Intake requests

`submit_task` takes the Task form, a title, a watched repository, an optional parent issue,
existing `sub_issues` (required for size L), and an optional initial `status` (`Backlog` by
default, or `Todo`). It validates the required sections, a nonempty Done when checkbox, and
the form's dropdown values in `internal/intake`; MCP only supplies the authenticated agent.
Claims and intake share `internal/requests.Once`: a UUID belongs to its agent, method and
arguments hash (intake hashes the normalized Task fields). Changed arguments are refused.
Field-only refusals are stored too; correcting those requires a new UUID. Refusals based on
configuration, the mirror, a dependency cycle or a child's current parent are not stored, so a
retry can succeed after state changes. Optional `_No response_` dropdowns become empty;
Blocked by accepts `none`, `None`, and `none.`.

**A task needs an identity before it has an issue number.** Ordinary Blocked by references are
`#12` or `owner/repo#12` (comma-separated, or `none`). `request:<uuid>` additionally names a
pending intake task, including one not submitted yet. This makes a pair of concurrent creations
with opposing dependencies expressible without predicting GitHub's next issue number. A new
issue with only existing issue references cannot itself close a cycle: nothing can yet refer to
its unknown number. Pending references must eventually be submitted and accepted. A never
submitted reference keeps only that link pending; a stored refusal or dead creation gives up
the link with an audit row and a comment. There is no cancellation/edit API in this task.
Parent/child links use existing issue references; they are hierarchy, not dependency edges.
Unknown ordinary issues are refused until mirrored. Before acceptance, outside any transaction,
intake reads each child's GitHub parent endpoint and refuses an existing parent. A parent can
still be assigned between this check and delivery; this is an accepted race, handled as a
failed link with a comment, without blocking the board updates.

**One acceptance transaction:** look up the request; validate; lock the singleton
`graph_lock(id=1) FOR UPDATE`; read the dependency mirror plus reserved intake edges; refuse a
cycle with its repository-qualified path; plain-INSERT the request result; enqueue
`CreateIssue` under order key `intake:<uuid>`, idempotency key `intake:<uuid>:create`; insert the
`intake` row and its reserved edges. The graph lock stays held through commit. Request identities
are aliased to their issue identities from creation receipts, including the interval before the
poller sees the issue. Conversely, after a lost creation reply, an issue already mirrored with
the creation marker supplies the alias even before the outbox receipt is recovered. The body
join runs only for creations not yet done; completed receipts do not scan mirrored bodies.
This prevents a concurrent acceptance from missing a committed pending edge, or confusing an
allocated issue with its earlier request identity. A dependency added on GitHub but not yet
mirrored can still hide a cycle; that is the accepted eventual-consistency limit.

Retries re-read the creation outbox state, so a revived dead creation returns pending and then
created instead of keeping a cached failure.

**Creation then follow-ups, restart-safe:** `intake.Service.Advance` scans completed creation
receipts and intake link writes that were refused during delivery. A transaction locks the
graph, then the intake row. The locked completion bit and the board write's cause key guard
board membership, Project/Status/Size and labels against new generations on concurrent scans
or restarts. Pending request dependencies defer only their links and get no `blocked` label.
Intake adds that label only for open blockers already linked in the mirror; reconcile adds it
once a newly delivered link is observed. Unresolved requests expire from task acceptance after
`INTAKE_BLOCKER_TIMEOUT` (default 24 h), with one comment naming the dropped link. A task closed
before its pending link resolves gets the same once-only notice. An absent parent, child or
blocker is given up with one `intake.link_abandoned` audit row and one cause-keyed comment on
the new issue naming the link. That comment is its durable terminal receipt, even if the
referenced issue later reappears. Refused outbox link writes already have a `write.dead` audit
row: Advance preserves it, finishes the link row with `abandoned: true`, and enqueues one
comment on the new issue. This also frees later writes on that issue. Other dead writes retain
the outbox's normal recovery policy. `followups_enqueued` becomes true once no link needs a
creation receipt; failed deliveries remain discoverable afterwards. `outbox.Enqueue` still
locks affected issues in sorted order. Only the outbox worker writes GitHub, under its leader
lease; Submit's parent preflight is read-only. `Run` scans every second and after restart.

Reservations supplement the mirror until their link write is done **and** the mirror positively
observes the link. Advance retires it under graph_lock once observed, given up, its creation is
dead, or its source issue is closed in the mirror. Closed issues need no mirrored adjacency list
to retire their reservations. This covers
stale or absent lists during delivery; afterwards the mirror owns the edge, including owner
removals, with the eventual-consistency limitation in §1. The poller never deletes reservations.

If creation becomes `dead`, Submit returns `failed` with its reason, including on a retry.
After committing acceptance, Submit waits at most its configured duration (2 seconds by default,
without a transaction held). It returns `accepted_pending` plus request id, or `created` plus
issue number if the creation receipt arrived. A retry checks the stored result first and promotes
pending to created from that receipt; it never repeats validation or issue creation. A returned
number confirms creation, not completion of every follow-up. The original form remains unchanged.

**Duplicates.** In the accepting transaction, under `graph_lock` (so racing submits are
decided one after the other), a new task is compared with every open issue of the watched
repositories and with every accepted task whose issue the mirror does not show yet (creation
queued, in flight, or delivered and not mirrored; a dead creation never counts, and once mirrored
the issue itself decides, open or closed). The rules: an equal normalised title (case, punctuation
and spacing ignored) in the same repository is refused, naming the existing one; in another
repository it is flagged. The `pg_trgm` score is of title and goal together, never of the title
alone (generic titles are alike without the tasks being the same): at or above `Refuse` (0.8)
refused, at or above `Flag` (0.5) accepted and flagged; the follow-ups label a flagged issue
`possible-duplicate` and comment once with the candidate (its issue number once it has one) and
score (the owner's `/dup-ok` and `/dup-of #n` settle it). The goal of a mirrored issue is its
Goal section only, between `### Goal` and the next heading. Every score at or above `Floor` (0.3)
is logged. The thresholds are `intake.Service.Duplicates`, set from configuration. A duplicate
refusal depends on the mirror, so it is not stored under the request id.

`blocked` is not intake's to write: reconcile adds it once the poller has seen a link (DESIGN §1),
so a task's own label waits at most one poll and one reconcile period after its link is made.

Accepted gap: a creation row revived by hand after it went `dead` (and the caller was told
`failed`) has lost its blocker reservations, so its blocker links are left out without a comment;
and a caller told `failed` may already have submitted again under a new request id, which then
creates a second issue. Reviving a dead creation is an operator's act; they check both.

Tests: `TestRefusals`, `TestCycleAcrossRepositories`, `TestRacingSubmitsCycleLock`,
`TestAcceptedTaskAndFollowupsOnceAcrossRestart`, `TestFollowupsLockedRecheck`, `TestSubmitRetryCreatesOnce`,
`TestBoundedWaitReturnsNumber`, `TestPendingReferenceResolvesAfterRestart`,
`TestCycleAfterLostCreationReplyMirrored`, and the HTTP/MCP
`TestSubmitTaskRetryLostCreationReply`. All database tests use storetest and private keys in the
shared test database.

## 3. Writes to GitHub: the outbox

**Transactional outbox.** No code calls a GitHub write directly. A state change inserts its
writes into `outbox` in the same transaction: either both commit or neither does.

`outbox(id bigserial, order_key, idem_key unique, kind, payload, state, attempts,
next_attempt_at, lease_owner, lease_until, outcome_unknown, created_at, done_at, result)`

- `order_key` is the issue (`repo#n`); writes not about an issue use their own key.
- `idem_key` is **derived from the cause**, never random: `cmd:<comment_id>:reply`,
  `sweep:stalled:<claim_id>:comment`, and for label and Status rows `field:<issue>:<field>:<generation>`
  (section 1). A cause processed twice (after
  a lost commit on failover, or a crash) produces the same key, and the unique index turns the
  second insert into a no-op.

**Delivery is at-least-once, so every write kind is idempotent:**

| Kind | How a repeat is harmless |
|---|---|
| add/remove label, set a board field, close/reopen | the result is a value; setting it twice is the same. Removing a missing label (404) is success |
| add "Blocked by" link, add sub-issue | "already exists" (422, "Content already exists") is success: GitHub's own automations add sub-issues between our check and our add |
| add to board | `addProjectV2ItemById` returns the existing item |
| linked branch | if `linkedBranches` already has it, success |
| comment | the body carries `<!-- coordinator:<idem_key> -->`. Before every post the worker looks for the marker in the issue's comments since the row was written; after an unknown outcome it first waits `settle` (60 s), and the row is marked "possibly sent" before each write, so a row taken over after a crash waits too. Looking every time also covers a row whose marking a lossy failover lost |
| create issue (intake) | the same marker in the body; the worker lists the repository's issues created since the row was written and matches the marker before creating one |

The comment marker also tells the coordinator's comments from the owner's (all are by the owner).
A duplicate comment remains possible if GitHub's list lags more than `settle`; it is harmless
text and the case is counted in the log.
*Tests:* `TestLostReplyDoesNotDuplicate` (the fake GitHub applies a write and drops the reply;
the retry finds the marker; one comment, one issue); `TestUnknownOutcomeOnIdempotentWrite`;
`TestSameCauseEnqueuesOnce`; the repeat case of each idempotent kind in `internal/github`.

**Ordered per issue.** Every transaction that enqueues rows for an issue first locks that issue's
row (`SELECT … FROM issue_state WHERE repo = $1 AND issue = $2 FOR UPDATE`) and only then takes
ids from the sequence. Two transactions writing for the same issue therefore commit one after the
other, and their row ids follow commit order; without the lock, a transaction holding id 10 could
commit after one holding id 11, and 11 would be sent first. The same lock serialises the
generation counter of section 1. A transaction that enqueues for several issues (intake with
"Blocked by" links, a sweep) locks their rows in sorted order, so two of them cannot deadlock; the
lock row of an issue is upserted before it is locked. An issue that does not exist yet (intake)
uses `intake:<request_id>` as its order key until it has a number.

**One delivery worker** in v1: the client sends at most one write a second anyway, so parallel
workers would buy nothing and add races. It takes one row at a time:

```sql
SELECT … FROM outbox o
 WHERE (o.state = 'pending' OR (o.state = 'inflight' AND o.lease_until < now()))
   AND o.next_attempt_at <= now()
   AND NOT EXISTS (SELECT 1 FROM outbox p
                    WHERE p.order_key = o.order_key AND p.id < o.id AND p.state <> 'done')
 ORDER BY o.id
 FOR UPDATE SKIP LOCKED LIMIT 1
```

and marks it `inflight` with `lease_until = now() + 2 min`. Long waits (a secondary-limit pause,
a primary-limit reset, a row's backoff) happen **before** a row is taken, so a held row only waits
for the 1 s pacing or its own `settle`; and **immediately before sending** the worker
renews the row's lease with a conditional update (through a hook the GitHub client calls before
every write of a delivery, after its rate-limit waits, so a delivery of several writes renews
before each) (`WHERE id = $1 AND lease_owner = $me AND
lease_until > now()`); zero rows → it does not send. The HTTP call's deadline (30 s) is far below
the renewed lease, so another worker (a second instance later, or this one after a restart) cannot
take the row while it is being sent. The query stays correct for several workers (`SKIP LOCKED`,
the `NOT EXISTS` order check), so more workers can come later without a new design. A row that
fails for good (a 4xx that is not "already done") becomes `dead`, blocks the later rows of its
issue (order matters more than progress), and is recorded (an `audit_log` row `write.dead` and an
error in the log) and shown on the status page as a failed write; no notice is sent for it.
*Tests* (`internal/outbox`): `TestOrderFollowsCommitOrder` (a transaction that enqueued first and
commits late is not overtaken by a later one that commits first; it fails without the row lock);
`TestNoSendWithoutTheRowLease` (a row whose lease passed to another holder is not sent);
`TestRowOfADeadWorkerIsDelivered` (a worker dies holding a row; it is delivered once after the
lease); `TestFieldWritesConverge`; `TestDeadRowBlocksOnlyItsIssue`; `TestNotLeaderDeliversNothing`.

**Read-after-write is not trusted.** After a write the coordinator does not read back to confirm;
the reply's status is the outcome, and reconcile looks later (section 1, rule 1).

**Retries and limits**. Per row: exponential backoff with full jitter, 2 s to 10 min.
A timeout, a lost connection after sending, a 5xx or an unknown error is an *unknown outcome*:
the row is retried under the same key with `outcome_unknown = true`, which makes the next attempt
check first (comments, issues). The client is shared by all workers: writes at least 1 s apart,
GraphQL and REST budgets read from the reply headers; when the primary limit is spent, calls
wait for its reset; a 403/429 secondary limit or `Retry-After` pauses **all** writes until the time
given (at least 60 s), not only that row. Reads use ETags.
*Tests:* `TestSecondaryLimitPausesAllWrites`, `TestPrimaryLimitWaitsForReset`,
`TestWritesAreSpaced` (`internal/github`); `TestSecondaryLimitPausesThenDelivers`,
`TestLostReplyDoesNotDuplicate` (`internal/outbox`).

**One writer at a time (leader lease).** `leader(name, holder, fence, lease_until)`, its one row
created by a migration. `$me` is a uuid made when the process starts, so a restarted process
never inherits an old fence. An instance becomes or stays leader with one statement:

```sql
UPDATE leader SET holder = $me, lease_until = now() + interval '30 s',
       fence = CASE WHEN holder = $me THEN fence ELSE fence + 1 END
 WHERE name = 'main' AND (holder = $me OR lease_until < now())
RETURNING fence
```

renewed every 10 s. The dispatcher, the outbox worker, the poller and the sweeps run only on the
leader. Each of their transactions begins, in the transaction helper, with the guard

```sql
SELECT 1 FROM leader
 WHERE name = 'main' AND holder = $me AND fence = $f AND lease_until > now()
   FOR SHARE
```

and aborts on zero rows. The shared lock makes a takeover's `UPDATE` wait until that transaction
ends, so no transaction of the old leader commits after the new one took over. An old leader
frozen inside a transaction must not block the takeover forever: the transaction helper begins
every transaction with `SET LOCAL idle_in_transaction_session_timeout = '10s'`, which ends such a
transaction (the project's roles cannot alter the app role, and a session `SET` is forbidden by
the pooler), and the takeover runs with `SET LOCAL lock_timeout = '5s'` and simply tries again at
the next tick. An instance that
lost the lease stops those loops at its next transaction. A GitHub call already in flight is
covered by the outbox row's lease, renewed just before the send (above); a process frozen
between that renewal and the send for longer than the lease is the one case left, and reconcile
repairs it (section 1). The MCP server runs on every instance; its transactions need no leader
guard because the fencing tokens and request ids guard them.
*Tests* (`internal/leader`): `TestTakeoverWaitsForTheOldLeadersTransaction` (the old leader's
lease runs out while it is inside a guarded transaction, once slow and once frozen past the idle
timeout; the takeover waits, and nothing of the old leader commits after it);
`TestExpiredLeaderIsRefused`; `TestOneLeaderAndGrowingFence`. That the fields on GitHub converge
after a takeover is checked with reconcile.

### Deployment and write scope

A live server pointed by mistake at the test suite's database could take a row the suite had
written and send it with the real token. Three rules make that impossible rather than unlikely:

- **Deployment stamp.** Every transaction tells the database which deployment runs it
  (`coordinator.deployment`, from `coordinator.deployment` in the configuration, set with
  `set_config(…, true)` like the other per-transaction settings). Every outbox row takes it as
  its `deployment`, and a worker takes only rows of its own deployment; rows of another (or of
  none) stay untouched, and the worker logs an error naming them once a minute. The test suite's
  rows are stamped `test`.
- **Write scope.** `tracker.github.write_scope` lists the repositories the coordinator may write
  to (taken from the repositories file); a repository not
  listed is only observed. A rule with `only_label` limits it further: new
  issues, issues the coordinator created (intake), issues carrying the label, and the pull
  requests of claims on those. Checked in SQL by `store.WriteAllowedSQL`, against the mirror
  as it is at that moment: by the outbox just before a row is taken (a row outside is set `held`,
  with the reason, and never sent: the record of what it would have written; `held` is final and
  does not block the rows after it) and by `claim_next` (nothing outside is handed out). Unset,
  as in the test suite, it allows everything; the server always sets it (the key is required, an
  empty list writes nowhere).
- **Separate databases.** See §5.

The scope check is `store.WriteAllowedSQL`, a condition embedded in each query (not a database
function), and it covers both issues of a link: a blocked-by or sub-issue write changes the
other issue too, so that one must be inside as well (not mirrored yet: the row waits and is
tried again, for an hour; after that it is held, since nothing outside the mirror is in scope). The outbox checks when it takes a row and again just before each write (a label
may go during a wait). A held write counts as queued for reconcile while its issue stays
outside the scope, so one decision is recorded once, not every round. Rows of no deployment
(written before stamps existed) are never sent and never hold up a deployment's own rows.

A repository's scope entry may say `only_label` (e.g. `e2e-test`): the coordinator may then
create, claim, merge and close only its own issues and those with the label there, and touches
nothing else in that repository. A watched repository outside the scope is mirrored and decided
on, and every write there is held, until the owner's last check switches it on.
`coordinator would-write [repo]` is the report of held writes, by repository, issue and kind, for
the owner's last check. Making a repository watched or writable is never automatic: it is a
change to the repositories file, made outside the coordinator. The
coordinator reads its watch list and write scope from that file
(`tracker.github.repositories_file`; in a test binary only, the environment's
`COORDINATOR_GITHUB_FILE` names a copy; the scope's entries are read strictly, and the file must
name the worker), and refuses to start without it; a change takes effect when the coordinator is
restarted. The switch command of (`write-scope-add`) is gone; `coordinator would-write`
stays, for the owner's last check before such a change.
Held writes are never sent, before or after the switch: they are decisions made from GitHub as it
was. After the switch, labels and board fields are decided again from GitHub as it is then (a
held field write stops counting as queued once its issue is inside the scope). One-time writes
held before (comments, new issues, links, branches) keep their keys and are not made again; the
report lists them, for the owner to do by hand if still wanted, and the switch says so. A task
submitted for a watched repository outside the scope is refused at intake with the reason (not
stored), rather than held; a creation held before reports `failed`.
*Tests:* `TestAnotherDeploymentsRowsAreNeverSent` (a live worker on the
suite's rows sends nothing and logs the refusal), `TestWritesOutsideTheScopeAreHeld`,
`TestLinksNeedBothIssuesInScope`, `TestScopeIsRecheckedBeforeTheWrite`,
`TestHeldRowDoesNotLeakIntoTheNext`, `TestUnstampedRowsDoNotBlockTheIssue`,
`TestReconcileRecordsAHeldWriteOnce`, `TestClaimsStayInsideTheWriteScope`,
`TestForkPullRequestIsOutsideTheScope`.

## 4. Inputs from GitHub: the poller

**Cursors in Postgres.** `cursors(repo, stream, since, etag)` for each stream: issues (`since`,
sorted by update), issue comments (repository-wide, `since`), PRs (no `since`: sorted by update,
descending, read until older than the cursor), reviews (per tracked PR), the board (GraphQL, by
position). Each poll re-reads an **overlap** of 5 min before the cursor, since GitHub's `since`
and its ordering are not exact, and the cursor moves only after every page of that poll is
handled. Unchanged pages come back 304 against the client's cached ETag and cost no primary rate limit.
ETags are per exact URL/page and cached with the body and pagination Link, not just one
ETag for a whole stream. The bounded cache evicts least recently used URLs. GitHub can keep
the same ETag when a full page gains a successor and omit Link on the 304; a full 100-item
page without a next link therefore probes the next numbered page (possibly empty) only
for the known issues, comments, pulls and reviews REST list endpoints with `per_page=100`
and no `before`/`after` cursor. At most ten speculative page requests are allowed per list
read; exhausting that bound returns an error rather than advancing a partial-stream cursor.
Other endpoints follow only server-provided links.
Only watermarks are durable; `cursors.etag` remains unused. A fresh
client reads unconditionally to rebuild its cache, since an ETag without its body cannot rebuild
an empty mirror. GraphQL board, dependency and review reads have no REST ETag.

`internal/poller.Poller` takes repositories and the board's login/number from its caller. `Run`
polls immediately and then every configurable interval (default 45 s); `Poll` is one round. The
caller renews the leader lease. A new poller or a changed leader fence rebuilds each stream
before using incremental reads. Rebuild success is tracked per repository and stream, so one
failure does not repeatedly force successful streams to start over. Each database transaction
starts with `Lease.Guard`; network reads and rate-limit waits happen outside transactions.
Failures are collected while other streams, repositories and the board continue. A failed
stream never advances an existing watermark. HTTP 301/404/410 and GraphQL NOT_FOUND on an
individual object delete its mirror rows and both directions of its dependency edges under
`graph_lock` only with repository-read evidence from the same round: comment/dependency/pull
lookups follow their successful list read; review lookups require a successful issues or pulls
stream. Losing the repository grant therefore preserves PR rows and returns the read error.
Issue-detail GETs refuse redirects, and a changed returned number or repository is treated as
gone rather than mirrored under the old identity.
Absence from the complete open-issue graph triggers a direct read of a previously open issue:
closure refreshes its mirror; absence alone is not proof of deletion.

**A rebuild reads history but does not execute it.** Dispatch requires `updated_at` at or after
the stored stream watermark minus the overlap, even during a full read. A stream with no
stored watermark establishes a baseline and dispatches nothing. Its observed event IDs are
recorded in the inbox without invoking handlers, so baseline items within the overlap cannot
execute on the next round either. Initial event watermarks are the later of the read-start time
and the greatest observed update; this also gives an empty stream a baseline. Subsequent
watermarks only advance to observed GitHub updates and never move backwards; empty readings
retain the previous watermark. First-baseline inbox records are deliberate exclusions even
when no consumer is registered. This policy applies to comments and PR lifecycle. A new PR's
review stream baselines only if the repository's `pulls` watermark was absent at the start of
that round. Otherwise its initial dispatch floor is the pre-round pulls watermark minus the
overlap, so reviews already present when a new PR is first seen are dispatched. That inherited
watermark is persisted before the review read so a failed read retries with the same floor,
even after the pulls watermark moves or the process restarts. Established review streams retain
their own watermarks.

Stream keys are `issues`, `comments`, `pulls`, `reviews:<PR number>` and
`reviewed-pull:<PR number>` under the repository;
`board` uses `<login>/<number>` as its scope. Review reads cover open PRs plus PRs in the
current incremental pulls window, allowing a last read on close/merge. `reviewed-pull:<n>`
records a closed parent’s revision after its reviews succeed, so an unchanged closed PR is not read
again just because the pulls window has not moved. A null marker records an open PR or pending
closed-PR read;
a failed final read stays eligible across window movement and restart. Observing an open state
clears the final-read marker, so closing within the same timestamp second still gets a final
read. Historical closed PRs
with no pending read outside that window are not read, even during rebuild. Open PR reviews are independent of the
parent timestamp: the live COMMENT review did not move the PR’s `updated_at`. Reviews use
GraphQL `fullDatabaseId`, `submittedAt` and `updatedAt`; REST has no review update timestamp.
Submission age alone never excludes a review. An update older than the watermark minus overlap
is excluded even if it first becomes visible now, as required by the baseline rule; the inbox
alone cannot make historical commands safe. Pending/unsubmitted reviews are not dispatched.
PR detail reads supply merge state. Migration 0003 owns `issues`, `pull_requests`, and
`board_items`; it leaves migrations 0001 and 0002 unchanged. Issue upserts are batched in groups of at most 100. Board snapshots keep
single-select fields with their own `updatedAt`, the item `updatedAt`, and absolute connection
position. Item and field updates reject older timestamps independently. A complete board read
and its cursor commit together; a known older project timestamp is rejected, and a timestamp
change during pagination causes a retry next round. Removed items are removed from complete
snapshots. Live add, field-change and remove probes each advanced project `updatedAt`; the
removed item was also verified absent from the database mirror. Project timestamps are not a
transactional snapshot or a deletion tombstone: changes within the same timestamp and unversioned absences still converge on subsequent fresh reads.

**Each event is handled once.** `inbox(source, source_id)` is unique: comment id, review id,
event id, `pr:<n>:merged`. Handling an event is one transaction: insert into `inbox`
(`ON CONFLICT DO NOTHING`; zero rows → already handled, skip), apply it to the state, and insert
its outbox rows. A command comment is therefore acted on exactly once even when the process dies
after acting and before saving its cursor: the re-read finds the `inbox` row. If a failover loses
that transaction, the command is handled again with the same `idem_key`s, so its GitHub effects
are not repeated (section 3). Commands are taken only from **issue** comments without the
coordinator's marker; on pull requests only the review stage's owner commands (`/uphold`,
`/drop`, `/spec`, `/review`, section 9) count, and only from the owner's account, because workers
can comment on PRs.
The poller registers handlers by kind (`issue_comment`, `pull_review`, `pull_opened`,
`pull_merged`, `pull_closed`), with repository-qualified source IDs. It inserts no inbox row when
that kind has no handler, except for explicit baseline exclusions. A handler receives the event
and transaction and must only change the database/enqueue outbox writes; it must not do I/O. Handler failure rolls back both inbox and
state. Issue-vs-PR type is immutable, so known mirror types classify conversation comments;
unknown objects are read from GitHub before dispatch. Coordinator-marked comments are excluded.
PR lifecycle inputs describe the observed open/merged/closed state, once per kind per PR; the
poller does not reconstruct transitions that happened entirely between polls. A reopen or second
close after that kind was already handled is not delivered again. This is an explicit limitation
for the PR lifecycle consumer in not a transition-complete event log.

After a failover that lost that transaction, the command is handled again, against the state as
it is then: commands are written so that this is harmless (`/approve` twice approves once,
`/release` of a released issue does nothing), and their replies carry the same `idem_key`.

*Who can write a command.* Commands count only from the owner's account. Workers' token may be
able to comment on issues (a token with the repository role Write can; the go-live trial reports
it), and workers run as the
same Unix user as the owner, whose `gh` login is on that machine; the isolation rests on the dispatcher
setting the worker token in the session's environment. A worker that deliberately used the
owner's login could post a command. Accepted for v1 and named here decides whether workers
get their own Unix user. The same holds for MCP identities: whoever can read the
checkout's `.env` (the owner's Unix user, so any worker) can mint a token for any agent name with
`agenttoken` and act as that agent. Same mitigation, same issue. And all sessions of one agent share
that agent's token, so one session can name a sibling's session id in `claim_next` or
`end_session`; ending a sibling's working claim still needs that claim's fencing token, but
the session ids are not secrets. A per-session secret would close it; not in v1.

*Tests:* `TestCommandOnceAcrossCrash` (kill between the transaction and the cursor save, restart,
the command's reply exists once); `TestPollerOverlapCatchesLateEvent` (the fake makes an event
visible only after the cursor has passed its timestamp, within the overlap; it is handled once); `TestDuplicatedAndReorderedEvents` (the fake delivers each
event twice and out of order; state equals a single in-order delivery);
`TestPRCommentIsNotCommand`.

**The owner's concurrent edits** reach the coordinator only through this mirror and are resolved
by section 1. The decision the brief asked for: the owner removing `owner:<agent>` while a claim is
open **releases** the claim and ends its session.

### Mirror sweeps

`internal/sweeps.Sweeper.Sweep` runs after the initial mirror rebuild; the service owns its
schedule and leader renewal. A short guarded transaction establishes first-run baselines and
reads the graph snapshot. Strongly connected group analysis runs outside any transaction. A
second guarded transaction rereads issues and links for unblock/template decisions, then
commits all new causes with `outbox.Enqueue`. There is no GitHub client or external I/O in a
sweep transaction.

- An open issue labelled `blocked` with at least one blocker, by link or by its text
  (`IssueBlockersSQL`), is unblocked only when **every** one is known closed. A blocker only the
  text names takes its closure evidence from the mirror or any link to it, and needs no link read. The watched issue mirror takes precedence; otherwise the edge's
  mirrored blocker state and `closed_at` supply closure evidence, including for unwatched
  repositories. Unknown states or missing versions prevent unblocking. Each closed blocker
  contributes `sweep:unblocked:<repo>#<n>:by:<repo>#<m>:closed:<closed_at>` and an
  `Unblocked by <repo>#<m>` comment; label removals coalesce into one field write. The same
  closure revision stays suppressed across rereads; a real re-close with a new revision can
  unblock again. Transitions entirely between polls with the same GitHub timestamp cannot be
  reconstructed.
- Each dependency edge records the start of its last successful complete list read, using the
  database clock. That start must be **later** than the chosen blocker's state/closure was
  observed. Rereads with the same state and closure time preserve the observation time, even
  when comments, labels or edits advance `updated_at`. That update timestamp still guards
  against stale mirror writes. Failed or omitted lists never advance freshness; a read already
  in flight when closure is observed cannot authorize an unblock. A newly observed unwatched closure therefore waits for a subsequent dependency
  read. These reads establish ordering, not a transactional GitHub snapshot; convergence still
  depends on GitHub eventually returning current links.
- Cycles among open watched issues are reported once per strongly connected group, with all
  members and one example cycle, on the lexically smallest qualified member. The cause hashes
  sorted members, so changing internal paths or removing/restoring the same group does not
  report it again. The search visits vertices and edges once (plus sorting). At most ten new
  groups are reported per round; recorded groups do not consume that allowance, so later
  rounds progress through the remainder. No cycle label or dependency link is written.
- Each watched repository stores its first-sweep baseline, even if empty. Only open browser
  issues created **after** that baseline are checked for headings emitted by
  `.github/ISSUE_TEMPLATE/task.yml`. A missing heading receives `needs-template` and one
  comment listing missing sections and asking the owner to remove the label after adding them.
  Optional fields still have headings in GitHub's form output; a section added to the form later
  (`newerSections`: Layer, open core) is never required. This checks section presence
  only, not intake's content rules. Coordinator-marked bodies are excluded. Historical issues,
  including ones first discovered later, are excluded. Restarts preserve the baseline; later
  edits or label removal do not cause another write because the owner controls that label.

Migration 0004 adds `sweep_decisions(cause primary key, repo, issue, decided_at)`, persistent
`sweep_baselines`, and the mirror's blocker state/version and observation/read timestamps.
Decisions and baselines are independent of mirror rebuilds and outbox retention. An insert
with `ON CONFLICT DO NOTHING` decides whether a cause is new **before** enqueueing its effects.
Sorted cause inserts and one call to Enqueue preserve lock order across racing sweeps. Comments
use `<cause>:comment`; labels use outbox generation keys. An enqueue failure rolls back the
new decisions too.

Reconcile owns full `blocked` convergence in **both** directions: desired `blocked` means
an open blocker exists. It adds the label for an open link, and removes its own `blocked` once
the issue has no blocker at all, by link or by text. This sweep owns only the closure path with its `Unblocked by` comment. Claims and
stalled or dead sessions are other sweeps' work. Sweeps do not change Status or any other label.

*Tests:* `TestSweepsOnceAcrossRaceRestartAndReread`,
`TestUnwatchedBlockerClosureAndReclose`, `TestMirroredIssueOverridesDependencyState`,
`TestUnblockWaitsForSuccessfulPostClosureDependencyRead`,
`TestDependencyReadInFlightAtClosureIsNotFresh`, `TestTemplateFirstRunBaselineSurvivesRestart`,
`TestTemplateExclusionsAndScope` (with positive control), `TestCyclesGroupMembersAndIgnoreTails`,
`TestDenseCycleGroupIsLinearSearch`, `TestCycleGroupsBoundReportsAndProgress`,
`TestCycleAnalysisReleasesTransactionAndRechecksLeader`,
`TestNotLeaderDecidesNothing`, `TestDecisionRollsBackWithEnqueue`, and
`TestTaskSectionsMatchForm`. Database tests use `storetest` and the fake GitHub.

## 5. Postgres through the pooler, and failover

**A live server and the test suite never share a database or schema.** Each deployment has its
own schema (`store.postgres.schema`, created and granted by `migrate <env> <schema>`; the
search path is set per transaction, with `public` after it for the extensions). A server records
its deployment in its schema's one-row `deployment` table at start, refuses a schema that belongs
to another deployment, and touches the row as it renews its lease. The test helpers
(`storetest.Open`) refuse to run while any schema of the database has a deployment touched in
the last two minutes. An end-to-end server runs in a schema of its own of the test database, as
a deployment of its own; while it runs, the suite does not.
A server also refuses a schema the search path does not resolve to, or one without its own
tables (missing, unmigrated or not granted: Postgres would silently use public's tables
instead). A graceful stop marks the deployment no longer live. The test helpers check before
migrating and on every open.
*Tests:* `TestLiveDeploymentsAreFoundInEverySchema`, `TestMissingSchemaIsRefused`,
`TestEmptySchemaIsRefused`.

**JIT is off** in every transaction (`set_config('jit', 'off', true)`). On a database whose
tables were never analyzed, as CI's always is, the planner's default estimates put short queries
over `jit_above_cost`, and each execution can spend hundreds of milliseconds compiling, once
per candidate row when a condition is a database function. The coordinator's queries are
short; JIT never pays for itself here.
*Test:* `TestJITIsOff`; CI itself, on its fresh database.

**No session state.** The app and the tests connect through PgBouncer in transaction mode
(both the production and the test database). So: no session-level advisory
locks (`pg_advisory_xact_lock` inside a transaction is allowed), no `SET` (only `SET LOCAL` inside
a transaction), no `LISTEN/NOTIFY`, no temporary tables, no named prepared statements: pgx runs
with `QueryExecModeExec` (unnamed statements, no statement cache).
*Tests:* `TestPoolConfig` asserts the mode; `TestNoSessionStateInSQL` scans the SQL in the code
and migrations for `SET ` without `LOCAL`, `LISTEN`, `pg_advisory_lock(`, `TEMP`; all store tests
run through the pooler. CI runs Postgres with a PgBouncer container in transaction mode in
front of it, so the same holds there.

**Transactions are short and never wait on the outside.** No GitHub call, model call, tmux
command or file read happens while a transaction is open. A use case reads, decides and writes
in one transaction, then the outbox and the dispatcher act after the commit.
*Test:* the store's transaction helper takes a function that receives only the transaction;
`TestNoNetworkInTransaction` runs the use cases with a GitHub fake that fails the test if called
while a transaction is open.

**Retrying whole transactions.** Every write transaction is safe to run twice, because it is
keyed: an `inbox` row, an `idem_key`, a claim's unique index, a fencing check. The helper retries
the whole function on serialization failure (40001), deadlock (40P01), read-only (25006, the
writer moved), admin shutdown (57P01) and connection errors (08xxx), with backoff for up to
90 s (long enough for a failover of the writer). An error during `COMMIT` is an **unknown outcome**: the
helper does not report failure; it retries, and the keyed design makes the retry either find the
work done or do it. MCP calls settle it with their request id (section 2); poller handling with
its `inbox` row; outbox enqueues with their `idem_key`.
*Tests:* `TestCommitUnknownOutcome` (a proxy in the test drops the connection right after
`COMMIT` is sent; the use case ends with exactly one effect); `TestRetriesWhileWriterMoves` (the
proxy refuses for 60 s; the call succeeds after).

**Isolation per transaction.**

| Transaction | Level | Why |
|---|---|---|
| claim, release, heartbeat, end, PR link | READ COMMITTED | the unique index and conditional `UPDATE … WHERE fence = …` decide; nothing depends on a read that could change |
| budget gate inside a claim | READ COMMITTED + `FOR UPDATE` on the provider row | serialises the decisions per provider |
| intake with "Blocked by" edges (cycle check) | READ COMMITTED + `FOR UPDATE` on the one `graph` row | two submits could each add half of a cycle; the lock makes the second wait and then see the first one's edge |
| outbox take / complete | READ COMMITTED + `SKIP LOCKED` | workers must not wait on each other |
| poller event handling, sweeps | READ COMMITTED | keyed by `inbox` / conditional updates |
| leader lease | READ COMMITTED, one statement | the `WHERE` is the compare-and-set |

**What a lossy failover can do, and why it is still safe.** If the last seconds before a failover
are lost, effects may already be on GitHub that Postgres no longer records (a claim that is gone,
a delivered row that is pending again). Repeat deliveries are idempotent; a lost claim shows on
GitHub as an `owner:<agent>` label with no claim, which section 1 treats as an assignment, and
the session of a lost claim has no row, so the dispatcher's reconcile ends it (section 6). The
work is claimed again normally. This is rare (it needs the database's writer to move while the
coordinator is still working) and converges without the owner.

## 6. Processes and recovery

**Intent before effect.** The dispatcher commits a `sessions` row (`state = 'starting'`, the
tmux name or Codex thread name it is about to use, the claim and its fence) before it starts
anything, then starts the worker, then commits `running` with the pid or thread id. Session names
carry the prefix `coord-` (tmux) / the issue (`<repo>#<n>`, remote control).

**On start, before taking new work, in this order:**

1. Check the schema version; refuse to start on a newer schema than the code knows.
2. Acquire the leader lease (section 3). Not leader → serve MCP only and keep trying.
3. Reconcile sessions with what really runs, **before** any lease is expired, so that an outage
   longer than a lease does not cost live work: `tmux -L <tmux_socket> ls` (prefix `coord-`), `claude agents
   --json` (pid, cwd, busy/idle), and the Codex daemon's threads (`thread/list`,
   `thread/read`). Live session with an open claim → renew its lease. Row `starting` with its
   process → adopted as `running` (the crash came between start and record); without one →
   failed, its claim released if no PR. Row `running` without a process → dead: release if no
   PR, else the claim stays in review. "No PR" is asked of GitHub (an open PR whose head is the
   claim's branch), not of the mirror, which is rebuilt only in step 5. A `coord-` process with no row or with a closed claim →
   ended (`/exit`, then kill after 60 s), and logged.
4. Expire claims whose lease is still past (the sweep, one transaction each).
5. Rebuild the mirror from GitHub (a full poll of every stream, ETags make most of it free).
6. Start the outbox worker: pending and expired in-flight rows are delivered as usual.
7. Start the poller, the sweeps and reconcile, the dispatcher.

**Kill-anywhere test.** The code has named crash points (`crash.Point("claim.after-commit")`), no-ops
in production and fatal in tests. `TestKillAtEveryPoint` runs a full claim → work → PR → merge
flow on the fake GitHub, killing the process at each point in turn, restarting it, and checks the
invariants (section 7). Points include: before and after each commit of a claim; after each
GitHub write and before marking its row done; between starting a worker and recording it;
between handling a command and saving the cursor.

**Workers that die, hang, or outlive their lease.**

- Died: the process (tmux pane / `claude agents`) or the Codex thread is gone. The session ends;
  the claim is released if there is no PR (a comment says so), and stays in review if there is.
- Failed: waits for its claim lease to expire (at most 15 min); the release sweep then returns
  the issue.
- Hung or waiting for input: the Claude session is `idle` with no PR, or the Codex thread `idle`
  with its last turn completed, for 30 min → a notice to the owner with the remote-control name
  (they can answer it from the phone). Still nothing after 24 h → the stalled sweep releases it.
- Running after its claim closed (released, expired, owner took it): the dispatcher ends it
  (Claude: `/exit` into the pane, kill after 60 s; Codex: `turn/interrupt`, then `thread/archive`);
  every MCP call it makes meanwhile is refused by its fence.
- PR merged while its session still runs: the merge closes the claim (`merged`) in one
  transaction with its writes; the dispatcher then ends the session the same way and removes the
  worktree.
*Tests:* `TestStartAfterLongOutageKeepsLiveWork` (the coordinator is down longer than the lease;
the worker survives and keeps its claim), `TestDispatcherDeadWorker`, `TestDispatcherIdleWorkerNotice`,
`TestDispatcherKillsOrphan`, `TestMergeEndsRunningSession`, with a fake process runner.

**As built.** `cmd/coordinator` reads one configuration file (`-config`, default
`config/coordinator.json`; see "Extension points") and runs steps 1–7 in this order. Step 3, as
built with the dispatcher (§9): the runner reports every session it runs every few seconds,
which renews the leases of the live ones; so for `RunnerWindow` (2 minutes) after a term of
leadership begins, the release sweep does not expire the claim of a dispatcher session starting
or running and not reported gone (a start whose report was lost counts too), and gives the runner that time to report it. A session the runner reports
gone is ended at once; if the runner is down, the claim is released after the window as before.
Sessions started by hand have no runner: a coordinator stopped longer than their lease releases
their claims at step 4 (the session gets the release comment and stops at its next refused call). Every instance serves MCP. The leader's parts run
per **epoch**, one term of the lease (one fence): the release sweep once, then the mirror
rebuild, retried until it succeeds, and only then the writers (the outbox, the poller, intake's
follow-ups, the release sweep, reconcile, the mirror sweeps). When the fence changes (the lease
lost, or lost and taken again) the epoch's parts are stopped and the next epoch starts from the
rebuild. A part that stops with an error ends the epoch too. Each part's transactions are also
guarded by the lease, except intake's follow-ups, which are idempotent under their row locks
(any instance could run them safely) and only run with the leader's parts to keep one writer.
`claim_next` hands out work only from a repository whose mirror was polled within two poll
intervals, so after an outage no agent is given an issue the owner closed or took meanwhile.

**Graceful shutdown** (SIGTERM or interrupt, deadline 30 s): the MCP server stops taking calls
(calls in progress finish), the leader's parts stop, and the leader lease is released last
(`lease_until = now()`), after every part has stopped. The outbox worker does not wait for the
call in flight: it hands the row back to `pending` with `outcome_unknown = true`, so the next
leader checks before repeating it. Each of these last database acts has 5 s; if the database
is down, the row stays in flight until its row lease ends and is then taken again (comments and
issues are looked for by their marker first), and the leader lease simply expires. Claims
and their sessions are **not** released: workers keep running in tmux and in the Codex daemon,
and a restart within the 15 min lease loses nothing (and after a longer stop, step 3 of the
start renews the leases of the sessions still running). This departs on purpose from the brief's
"release leases" for claims: releasing them would stop work that is running fine; the leases
released are the leader's and the outbox rows'.
*Tests:* `TestStopDuringDeliveryHandsTheRowBack` (pending + unknown, then exactly one comment),
`TestServerTurnsATaskIntoAMirroredIssue` (the leader row is free after a stop),
`TestWritersWaitForTheRebuild`, `TestLeadershipLossStartsANewEpoch`, `TestSecondInstanceTakesOver`,
`TestStaleMirrorHandsOutNoWork`. Not tested: the signal handling and the 30 s deadline in `main`.

## 7. Testing

- `go test -race ./...` always, locally and in CI.
- **Against the test database** (through the pooler; CI uses its own Postgres and
  PgBouncer containers, never the production database): every store function; the concurrency tests
  above with many goroutines racing claim, release, heartbeat and outbox delivery; the fault
  tests (crash points, connection lost at `COMMIT`, writer refusing for a minute).
- **The test database is shared** by every branch and every agent at once: tests keep their data
  apart by key (their own repository name, order key, leader row), never by truncation; migrations
  only add, so tests accept a database already at a newer branch's version; and two open branches
  never use the same migration number: each branch takes its own when it starts, so numbers may
have gaps until the others merge. `CheckSchema` therefore compares sets (every migration the
program knows is applied, none it does not know), not the highest number.
  CI migrates a fresh database of its own. Rows that cannot be kept apart by key (one per
  provider: the budget's readings) live in a schema of the test binary's own
  (`storetest.OpenSchema(t, "test_<package>")`: that name, the run's start time and a random
  suffix, migrated once per binary), so packages and runs going at the same time (two branches,
  an agent and its reviewer) do not see each other's; a run drops the schemas of runs started
  more than 30 minutes before (a test binary stops at its 10-minute timeout).
- **A fake GitHub** (in-process HTTP server) for unit and flow tests: per-issue state; reads that
  lag writes by a configurable time (eventual consistency); replies that are dropped after the
  write is applied; 5xx; 403 secondary limits with `Retry-After`; duplicated and reordered events;
  "already exists" races (an automation adding a sub-issue between our check and our add).
- **A few tests against real GitHub**, behind a build tag, on a throwaway test issue in this
  repository that the test creates and closes again.
- **Invariants checked after every randomised run:**
  1. at most one open claim per issue (also enforced by the index; the check proves the index
     exists);
  2. no action with a stale fencing token changed anything (the fake and the database log every
     accepted action with its token);
  3. every outbox row is `done`, or still `pending`/`inflight`/`dead` and counted; none lost;
  4. labels and Status on the fake equal the desired values within `settle_timeout` plus one
     reconcile period after the last change;
  5. every GitHub effect happened at most once observably (one comment per `idem_key`).

## 8. Budget: readings, gate, logins, sessions

**Where the figures come from.** The coordinator cannot ask Claude or Codex for usage itself:
the logins are the owner's, on the runner's machine, and the service runs as its own user with
the home hidden. The deployment's writers (a status line, timers) run as the owner and publish into
one folder (`usage.dir`), which the service reads read-only, in this file contract (version 1;
files before it are read too):

| File | Written by | Holds |
|---|---|---|
| `claude.json` | the Claude Code status line, when a session changes or confirms a figure | the latest change per window across sessions, including drops, with the time it was last confirmed ([reference writer](guides/budget-and-sessions.md#reference-status-line-writer)) |
| `codex.json` | a timer of the deployment | `account/rateLimits/read`: some plans report only a weekly window |

**Readings.** `usage.Source` is the boundary (Extension points); `usage.Dir` the one
implementation. It names a window by its length (300 minutes `5h`, 10080 `weekly`). In a
version 1 file the length is required and the key must be its name; a file without
`schema_version` is an older one, where the length decides when given (a writer may have chosen
its keys by position) and, without one, only Claude's keys count (Claude Code reports them by
name). It leaves out,
as unknown, never as spare: a missing file; a file whose `tool` is wrong, whose
`schema_version` is not 1, or without `updated_at`; a measurement more than five minutes in the
future; a percentage missing, null or outside 0–100; a window of another length, or whose key
and length disagree, or also listed as unavailable; a window whose `resets_at` has passed. Two
keys for one window (an older file) keep the higher figure. A window's optional `measured_at_us`
gives its measurement in Unix microseconds, in or before the file's `updated_at` second.
Otherwise the measurement is `updated_at`. The leader's `usage` part
(`usage.dir`, every `usage.poll`; like every part, it starts only once the leader's first poll has
rebuilt the mirror, so with GitHub unreachable no reading is taken) inserts a row into `usage_readings` only for a measurement
newer than the last stored for its provider and window (one row per measurement: a unique index,
migration 0015), and drops rows older than 30 days. A missing provider file clears its stored
readings (migration 0054). A failed read or a partial report does not clear them.
`usage.Latest` gives each window's last uncleared row with its age, by the database's clock. Without
`usage.dir` nothing is recorded and every window is unknown.
*Tests:* `TestReadsContractV1`, `TestOldFilesAreNamedByLength`, `TestV1KeyAndLengthMustAgree`,
`TestDoubtfulReadingsAreLeftOut`,
`TestDuplicateWindowTakesTheHigher`, `TestMissingFilesAndFolder`,
`TestRecorderStoresNewMeasurementsOnce`, `TestRecorderDropsOldReadings`,
`TestUsageRecorderFollowsTheConfig`, `TestStatusLineRefreshesPublishedFigures`, `TestStatusLineLatestChangePerWindow`,
`TestStatusLineConcurrentSessions`, `TestBudgetFollowsStatusLineInOnePoll`.

**The gate.** `coordinator.budget` holds each provider's limits: the windows it must
report (e.g. `weekly` only, for a plan that reports no 5-hour window), routine and urgent limits (e.g. routine 75%, urgent 95%), and for
Codex the coordinator's own orchestration (warn and stop thresholds; nothing uses it before the
coordinator runs models itself); an empty `providers` is refused (leaving `budget` out is how
the gate is turned off). A provider's state is *known* when each of its windows has a stored
reading younger than `stale_after` whose window has not reset since; its figure is
the highest of the windows that are known, *even when another is not*. `claim_next` asks
`budget.Decide` inside its transaction, after `SELECT … FROM providers WHERE name = $1 FOR
UPDATE` (§2):
- a known window at or above routine: only issues labelled `urgent`; at or above urgent:
  nothing, whatever the other windows say (an unknown window never makes work possible). While
  another window is unknown (it may be past urgent), that urgent work too is one session at a
  time. The answer says why (`budget: codex at 72% of its weekly window (routine limit 65%);
  only urgent work`).
- every known window under routine and all known: everything.
- under routine but a window unknown (missing, older than `stale_after`, or reset since): one
  session of the provider works at a time: the call is refused while any of its agents holds a
  working claim (a claim in review does not count), with the reason per window. The lock makes
  that exact under concurrency.
- an unassigned issue whose `Prefers` names the other provider is left to it while that provider
  has no known window at its routine limit (unknown still lets it take one session); otherwise
  the issue goes to whoever asks, and an agent finding nothing is told that such issues are left
  to the other provider. `Prefers` is the form's own field: the last `### Prefers` heading at the
  start of a line with its answer alone on a line below, so an example quoted earlier in the body
  does not count; no answer, or another, is `any`. The owner's `owner:<agent>` assignment wins
  over `Prefers`.
- an agent of no budgeted provider (`other`) is not gated. Running sessions are never touched:
  they finish.
*Tests:* `TestEvaluate`, `TestAllows`, `TestPolicyCheck`, `TestDecideUnknownAllowsOneSession`,
`TestDecideLimitsAndPrefers`, `TestDecidePartlyKnownOverLimit`, `TestDecideIsSerialised`, and
through `claim_next` `TestBudgetGateSerialised` (16 concurrent claims, unknown reading: exactly
one), `TestBudgetLimits`, `TestBudgetPrefers`, `TestBudgetPrefersReadsTheFormField`,
`TestBudgetFollowsTheConfig`.

**Notices.** `notify.Notifier` is the boundary; `notify.Alertmanager` posts the notifier's
contract to the URL in the variable `notifier.alertmanager.url_env` names
(`NOTIFY_URL`, from the app's settings); a configured notifier whose variable is unset stops the
start. `notify.Incidents` keeps a part's incidents current: each round it posts every firing
incident again with an end 15 minutes ahead (the notifier announces it once and repeats it on its
own rhythm), and ends one that stopped firing (posted with the present time, again next round if
the notifier was down; after a restart an incident no longer posted ends at its time). The
notifier knows an alert by all its labels, so an incident whose severity or route changes has
its old alert ended in the same round. The leader's `budget` part checks every minute, through
route `notifier.alertmanager.routes.budget` (the notifier announces the end): a known window
at the routine limit is a `warning` (`budget-<provider>`), at the urgent limit `critical`,
ended when it is under again. A provider with `warn_unknown_after` whose newest reading of any window is older than that, or missing, is a
`warning` (`budget-unknown-<provider>`: its writer is likely broken, and the gate lets one
session at a time), ended when a figure arrives. Claude has none: its figures come only while a
session runs, so a quiet night is no fault.
*Tests:* `TestAlertmanagerPostsTheContract`, `TestAlertmanagerRefusalIsAnError`,
`TestIncidentsRound`, `TestIncidentsSeverityChange`, `TestIncidentsGiveUpAfterThreeTries`,
`TestWatchNotices`,
`TestWatchUnknownForLong`, `TestExampleBudget`, `TestNotifyURL`.

**Logins.** Workers run on the owner's logins on the runner's machine, which only the owner
can renew. The deployment checks them as the owner and publishes `auth/<provider>.json` in the usage folder:
Claude from `claude auth status` (logged in, expiry; local state only: no call without a model
turn proves a Claude login works, so for Claude only expiry and logout are seen; a revoked login
whose local state still says logged in is not), Codex from the app server (`account/read`, and
`works` when `account/rateLimits/read` succeeds; no expiry). Nothing secret is in them.
`auth.Source` is the boundary, `auth.Dir` the implementation (version 1, the right tool, a time
not in the future). The leader's `auth` part (`coordinator.auth`, every minute) stores each check
once in `auth_checks` (migration 0016; 30 days kept) and judges each provider, by the database's
clock, ignoring checks dated more than five minutes ahead of it:
- *failed* when its expiry has passed: the newest expiry any check reported, kept through checks
  that could not tell; or when the last two checks, both younger than `stale_after`,
  each say it does not work: logged out, or logged in with the authenticated call refused (the
  server answered with an error: `works: false` with an `error` starting `RuntimeError`; any
  other error is the check failing, not the login). A check that could not tell (no status; the tool would not
  start; a timeout) is no evidence, and one bad check alone is not a failed login;
- *expiring* when that expiry is within `warn_before`;
- *unknown* with no check or a stale one (the checker has stopped), or one that could not tell,
  or a single bad check; *ok* otherwise.
Notices, route `notifier.alertmanager.routes.auth`, each naming the command the owner
runs (`claude auth login`, `codex login`): a `warning` `auth-expiry-<provider>` from `warn_before`
ahead of the expiry until the login is renewed (past the expiry too, so it is never "ended" while
nothing changed); a `critical` `auth-failed-<provider>` while failed; a `warning`
`auth-unchecked-<provider>` while there is no recent check (the deployment's checkers),
whatever else holds (a renewal after a stopped checker is not seen). Each is posted every round while it lasts (the notifier repeats it on its
own rhythm) and ended when resolved. A failed login is in the gate (`budget.Decide`): the
provider gets no new claims (the reason starts `login:`), its `Prefers` issues go to the other
provider, running sessions are left alone; an unknown login holds nothing back.
*Tests:* `TestDirReadsTheChecks`, `TestJudge` (18 cases), `TestRecordOnce`, `TestWatchNotices`
(auth), `TestInWords`, `TestDecideFailedLogin`, `TestExampleAuth`, `TestBudgetFollowsTheConfig`,
`TestAuthPartRuns` (the part runs in the epoch).

**The per-session ceiling.** One runaway session must not eat the routine share. The
counts come from the sessions' own transcripts, read as the owner by a timer of the
deployment (e.g. every 2 minutes; Claude's subagents counted with their session) and
published as numbers only in `sessions/<tool>-<id>.json` of the usage folder: what each
session spent in each worktree (`<repo name>-<issue>`) and when it first did. A session works in
the worktree its own tool calls' input named last, or its starting folder when that is one
(agents may start in a repository's checkout and reach their worktree by path); each step's tokens go to the
worktree it works in then, so a look into a sibling worktree, or a worktree named only in a
brief for a subagent, does not move its work there. `ceiling.Source` is the boundary, `ceiling.Dir` the implementation. Tokens are input +
output + cache writes + a tenth of cache reads (their price; a long session re-reads its context
every turn). The leader's `ceiling` part, every minute, decides each working claim (claims in
review are not counted) in its own transaction, guarded by the leader lease, locking its session
and then the claim (the order `end_session` uses):
- a claim is charged what the sessions of its agent's provider spent in its worktree *since the
  claim*: `claim_session_tokens` (migration 0017) keeps each one's baseline (nothing when the
  session began in the worktree after the claim opened, however late the coordinator first sees
  it; else its count at first sight) and its highest count since (counts only grow: a lower one,
  a file read half-written, changes nothing). Work a session did before, or for an earlier claim
  of the issue, is not charged. The total is in `claims.tokens`.
- at the ceiling for the issue's Size (`coordinator.ceiling.tokens`: e.g. S 4M, M 8M, L 16M;
  only S, M, L; `default` without a size) it sets `wrap_up_at` once
  (never restarted) and comments on the issue, in millions of weighted tokens; from then on
  `heartbeat` answers with `wrap_up` (push what you have and open the PR, or release).
- after `grace` (e.g. 15 minutes), or at once past `hard` × the ceiling (e.g. 1.5) whether wrapped up or
  not, the claim is due to stop. Deadlines come from the stored state, so they are kept when no
  readings arrive. Before stopping, GitHub is asked for an open pull request from the claim's
  branch that closes the issue (outside any transaction; the mirror may not show it yet): if
  there is one the claim is left to the PR flow, and if GitHub cannot answer, to the next round;
  a pull request that does not close the issue would never move the claim, so it saves nothing. Then, under the locks
  again, the claim is closed (`token ceiling`, a comment naming its branch, the issue back to
  Todo) and its session ended. A session started by hand stops when its heartbeat is refused
  ; the dispatcher will stop the process itself.
The ceilings are a first guess, to be tuned from what real sessions use.
*Tests:* `TestTokens`, `TestDirReadsSessions`, `TestCeilingWrapUpThenStop` (baselines, two
sessions, the next claim of the issue), `TestCeilingHardDefaultAndLeftAlone`,
`TestCeilingStopsOnlyWhenSure` (an open PR, GitHub down, no readings, not the leader),
`TestCeilingDipsAndLateSight`, `TestCeilingPullMustCloseTheIssue`,
`TestLimitsCheck`, `TestExampleCeiling`, `TestBudgetFollowsTheConfig`, `TestCeilingPartRuns`.


## 9. The dispatcher

**Going live (the go-live kit).** New worker sessions start only while the
configuration allows it (`dispatcher.enabled`) **and** the owner's run-time switch is on (reviews
need only the configuration)
(`switches`, migration 0023; no row is off). `coordinator go-live on` throws it after every precondition
and a trial of the worker's GitHub token on throwaway branches pass (`internal/golive`; the trial
runs in the written repositories that are not public, or those `-trial-in` names, each a written
one: it leaves a closed pull request and issue behind, which a public repository's history should
not carry, and a public repository's rulesets and access are still checked by reading them; with
nothing left to try in, `go-live on` refuses; the
rulesets on `main` and on the trial's bases, and the worker's access, are managed outside the
coordinator, which the kit only checks: active, pull requests only, merge commits only, no
force pushes, only Admin bypassing; the kit reads the service's own settings, over any `.env`, and refuses a
database of another deployment; a worker start queued before a pause is not handed out while off, a review's is);
`coordinator dispatcher off` undoes it at once, with no deploy. Off, the dispatcher still watches, ends
and cleans up the sessions already running, and still starts the review stage's reviews (the
switch holds work; a review only reads). A deploy has to keep reviews out too:
`coordinator dispatcher hold` sets a second switch (the `switches` row `deploy_hold`) under which
no new session of any kind is made or handed to the runner and no split draft is taken; running
sessions and reproducers go on. `go-live on` lifts it, after turning the owner's switch on, so
that a failed write leaves the hold. The runner reads the workers' GitHub token's expiry
from GitHub (the header `github-authentication-token-expiration`) every six hours and sends it
with a sync (`runner_syncs.worker_token_expires`, migration 0027); the dispatcher's notice
`worker-token-expiry` warns from 14 days ahead. Claude Code asks once per repository whether to trust it, and
an interactive session waits there: the runner refuses to start a Claude worker in a
checkout that `~/.claude.json` does not trust (`runner.ClaudeTrusts`, keyed on the main
checkout, as Claude Code keys worktrees), `coordinator go-live check` checks every checkout, and the
notice `worker-silent-<repo>-<n>` (in notice names `<repo>` is `owner-name`, its `/` made `-`, and
`<n>` the issue's number) fires when a started session shows no activity for 5 minutes
(a dialog the runner sees gets its own notice at once).

A worker's pull request that goes into conflict with its base after another merge is
handled like changes requested, with no label: the dispatcher asks GitHub about each open claim
in review whose session is gone, at most every 5 minutes (`mergeable_state` "dirty"; GitHub
computes it lazily, so "unknown" waits for the next check), and records when the conflict was
first seen (`claims.conflict_at`, migration 0028). Such a claim is resumed in its worktree with
`ConflictPrompt` (merge the base, resolve keeping both sides' intent, test, push; never rebase or
force-push), `claims.fix_reason = 'conflict'`; changes requested go first (their prompt says to merge the
base when the pull request conflicts), and a conflict still there after that gets its own round.
The round ends when the branch moves (GitHub is then asked again at once) or the session ends
without that (abandoned), recorded in `conflict_round_ended_at`, apart from the changes rounds'
`fix_pushed_at` and `fix_abandoned_at`, so neither kind hides the other's work. A conflict first
seen before the last conflict round ended starts no new round, so a round that did not resolve it
does not loop. A conflict round, and the notice, need GitHub to have said "dirty" since the last push of any
round (`conflict_seen_at`, cleared by every push; right after one GitHub answers "unknown" for a
while), so a changes round that resolved the conflict starts no conflict round. A conflict that
has lasted 30 minutes is the notice
`worker-conflict-<repo>-<n>`, unless a round's session is running. A closed or merged pull request
clears it. The status page shows "Conflict", "Resolving" or "Fixing". The prompts read the pull
request's base branch, never assume `main`.

A worker's pull request whose checks fail after its session ended (a test that fails on CI
only, a check added on the base) is handled the same way (`checks.go`): the review stage waits for
green checks, so nothing else would move it. The dispatcher reads the checks of the branch's
head of each open claim in review whose session is gone and that no round is fixing, at most
every 5 minutes, and records when red was first seen on that head (`claims.checks_red_at`,
`checks_red_head`, migration 0040). A new head is new evidence; a rerun on the same head (pending)
keeps it, so a flapping check neither earns another round nor restarts the notice's clock; green
clears it, and so does every push of any round.
Such a claim is resumed with `ChecksPrompt`: the failed check runs as GitHub reports them (name,
title, summary cut to a few lines, link; data, not instructions, stored in `checks_failures` when
the round starts), find the cause in the logs, fix it if the change causes it (a test that
depends on its environment is made independent of it, never weaker), or, if it does not, change
nothing and say why. Before it starts, the round reads again that the pull request is open and
its head is the red one and still failing (pending waits; green clears the evidence), and it
never starts while the pull request's independent review runs. `claims.fix_reason = 'checks'`;
requested changes go first, then a conflict on record (`conflict_at`).
The round ends when the branch moves (the checks are read again at once, on the new head) or
its session ends without that (abandoned), recorded in `checks_round_ended_at`. Red seen before the
last checks round ended starts no other round, and a claim has at most 2 checks rounds
(`checks_rounds`; a round whose session never started gives it back). The failed checks are
bounded in the prompt: at most 10, each name and title on one line, links only as https, a
summary cut to 12 lines, the whole section to about 8 kB, between markers. Red that has lasted 30 minutes is the notice `worker-checks-<repo>-<n>`, unless
a round's session is running; green, or the claim closing, ends it. The status page shows
"Checks red" or "Fixing checks". Likewise `owner-token-expiry` for the owner's
token that manages the repositories, from the repositories file's `owner_token_expires`, which the deployment
checks against GitHub.

**The review stage.** Every worker pull request (its author the machine user) is reviewed
independently before a maintainer may merge it. Cross-model always: Claude reviews
Codex's work and Codex Claude's; there is no same-provider fallback, and the database refuses a
review whose provider is the author's (`reviews`, migration 0029). A review is queued when the
pull request's head is new and its checks are green (`queueReviews`, every 2 minutes per pull
request), and only while no fix round runs, no dispute is pending, no finding waits for the
owner, and the loop is not stopped. It waits (`state = 'waiting'`, the pull request In Review)
while the other provider is over its routine budget, its login failed or it has no free reviewer
place, and starts as soon as it can; after 30 minutes the notice `review-waiting-<repo>-<n>` fires.
Review sessions have places of their own per repository and provider (`reviewers`, 1 by
default), apart from the workers', so a repository held at 0 workers is still reviewed; they
count against the machine's cap and the budget like any session, start while the dispatcher is
enabled whatever the run-time switch (a review only reads; its start and its reproducers are
handed to the runner with the switch off too), and stop at
the token ceiling of size S whatever the issue's size (`ceiling.Watch.reviews`). Reviews and
arbitrations run on the models `coordinator.dispatcher.review_models` names, whatever the issue's
size or type; without it, on the work's policy.

*Minimal context, enforced.* Each review is a fresh session (a new session id, never resumed; a
new head gets a new session) in its own new worktree, detached at the reviewed head
(`review-<repo>-<pull>-<sha>-<session>`, never the worker's: no file, log or build output of the
author's), removed when the session is gone.

*Reviewers run like workers*: no permission prompts and no sandbox,
so nothing a reviewer needs (its toolchains, the tests, its one tool) is refused, and nobody has
to answer. What keeps a review clean is everything else above and here, not a sandbox.

A Claude reviewer runs `--setting-sources ""` (none of the owner's user settings and none of the
pull request's own `.claude/settings*.json`: only the file `--settings` names; `--restricted`
would do the same but refuses `--dangerously-skip-permissions`),
`--tools Read,Grep,Glob,Bash`, `--dangerously-skip-permissions`, `--add-dir` for each of the runner
file's `claude.review_dirs` (where the RULES files are), no remote control, and settings with `autoMemoryEnabled: false`,
`skipDangerousModePermissionPrompt: true` (the owner's user settings, which answer that question
for workers, are not loaded), the environment `runner.ReviewEnv` (no GitHub token, no git
credentials, no SSH agent; gh reads no configuration folder, so not the owner's login on disk; git reads no global or system configuration) with `runner.ToolPath`, and one MCP server, `review`, with a token made for
that session. Its worktree is trusted before it starts, as a worker's is.

A Codex reviewer's thread is `sandbox: danger-full-access` with `approvalPolicy: never`, and its
one MCP server `review` has `default_tools_approval_mode = "approve"`, which a tool call needs
when the approval policy is `never`.
Its temporary files and build cache are in a new folder of its own in the worktree
(`.coordinator-review-*`, a name nobody chose; no review reads another's), and its environment is
the core one (`shell_environment_policy.inherit = "core"`) plus `ReviewEnv`, never the daemon's.
It is a new stored thread (never resumed; memories off; adopted on a retried start by its
worktree, which is this review's alone; ended like a worker's thread, its turn interrupted and
the thread archived). Not an ephemeral thread: the daemon can neither name nor archive one, and
drops it once the runner disconnects, before its turn ends.
Every MCP server Codex is configured with is turned off for it but
`review` (the names from `codex mcp list --json`; without that list no reviewer starts).

The review endpoint `/review` is an MCP server apart from `/mcp`: its bearer token is a running
review's own (only its hash kept; valid only while the review runs, its session is not gone and
its claim is open; removed from the dispatch row once the start is done), and it reaches one
tool: `submit_review` for a reviewer, `submit_arbitration` for an arbiter, `submit_verification`
for a verifier. No issue, claim, board or other review is reachable.

*Running the pull request's code.* Tests are the pull request's code; a reviewer runs them as the
owner's user, the same trust as the worker session that wrote them (which already runs as
the owner with full access). Every reviewer runs with `runner.ToolPath` (the toolchains in the
user's home, cargo first), since a user unit's PATH often has none of them. A compiler wrapper
is off for reviewers (`RUSTC_WRAPPER` empty) and cargo is offline. The coordinator's own reproducers (disputes) still run in `bwrap` (`runner.Sandboxed`:
no network, no host socket, the environment cleared, the machine read-only but the toolchains,
the worktree the only writable place); bubblewrap must be installed.

*Skipped tests.* A review session is given no test database or other service CI may provide, so
tests that need one are skipped there, and a test command still succeeds. The review stage does not
give a review a database of its own; it makes the skips visible. The reason: the stage reviews any
repository and cannot know what its tests need (a server, roles, a pooler), and creating databases
would hand an unsandboxed session that runs the pull request's code the rights to do so. CI is
where a repository provides such services, and a review is queued only once the head's checks are green. So the prompt tells
the reviewer to name every skipped test in `skipped`, and the posted review lists them as not
passed, with each CI check run on the reviewed head and its conclusion, as read when the review was
queued (`reviews.check_runs`). Green includes skipped and neutral runs, so the review calls CI
successful only when at least one run concluded success and none failed. Neither the coordinator nor the review checks which run, if any, ran those
very tests, and the list is the reviewer's own report.

A finding's evidence: only a blocking finding has a proof of its own (`review_findings_check`); a
note that comes with evidence keeps it in its text, so one refused record never loses a
whole review.

*Input.* The prompt is the owner's approved text, `prompts/reviewer.txt` (built into the program;
it changes only by a reviewed pull request), followed by what the coordinator fills in: the SPEC
(the issue's Goal, Context, Requirements, Done when, Not in scope, Layer and Touches, and the
owner's later comments, which amend it; anyone else's comments are left out), where the DIFF is
(`git diff origin/<base>...HEAD`; from round 2 also the delta since the last reviewed head), the
RULES (AGENTS.md, and the files `coordinator.dispatcher.rules.review` names), and from round 2 the SETTLED and OPEN findings.
Never the pull request's description, a worker's transcript, earlier reviews' prose, or anything
from a maintainer. The SPEC given is stored with the review.

*Output, checked by `submit_review`.* One call with stage `review`: the verdict (clean or
changes), the findings (`id, severity, file, line, claim, proof, suggested_fix`), what it ran, the tests
skipped there,
and an optional `spec_unclear` question. A blocking finding needs proof: a reproducer (and its
command, a test command with no shell, `reviews.ReproducerArgs`), or a SPEC quote (which
must be in the SPEC given), or a RULE quote; otherwise it is refused, as is a clean verdict with
an open blocking finding, or changes with notes only. Notes never block. A finding that the code
breaks a SPEC or RULE line is blocking (the prompt's first SEVERITY rule): a note whose proof is a SPEC or RULE line is refused, so it cannot be downgraded. A
clean verdict on a pull request that changes code (any file but prose, read when the review is
queued, `reviews.changes_code`, migration 0031) needs the tests run: `checked` must name a test
command and its outcome, and not say that nothing could run (`reviews.RanTests`), and `skipped`
must be given (`[]` when no test was skipped). The refusal for a missing test run says which part
was missing and lists the accepted forms. When every session of a review ends with that as its
last refusal (`sessions.tests_refused`, migration 0047), the failed review also stops the loop
(`review:stuck`, one comment, the stuck notice in place of the failed one); `/review` sets the
review aside and the same head is reviewed again, with no round added. In round 2+ an OPEN
finding the reviewer lists by its id stays open, one it does not list is closed as fixed, a new
blocking finding on a file outside the delta needs a reproducer, and a finding whose fingerprint
(file, rule or proof, claim, as lower-case words) matches a SETTLED one is refused. Only then does
the answer show the pull request's description, as data; a second call (stage `notes`) gives one
note per claim the diff does not support, and the review is posted (a reviewer that never sends
notes has its review posted when its session ends). Findings are numbered per pull request
(`review_findings`, F1, F2,...). The coordinator posts one review (event COMMENT, the head
reviewed, by whom, which round): clean puts `review:clean` on the pull request; changes puts
`changes-requested` on the issue, and the same worker is resumed by the fix rounds above (its
prompt says to answer the findings; the coordinator's own label does not wait for GitHub's label
history, which the owner's does), also when a fix
round still under way records its end after the request (`claims.fix_owed`, until a round starts). A new head takes `review:clean` off. A review is applied to the
findings only when it is posted: one superseded, stopped, or whose claim closed meanwhile changes
nothing and is never posted.

*Disputes (case 1).* The worker answers each open blocking finding with `answer_findings`
(the claim's holder only): fixed, with the commit, or disputed, with the reason and the evidence.
Before the next round, each dispute is settled once, and the decision is final for the pull
request: a finding with a reproducer is run by the runner on the pull request's head in a fresh
worktree, in the sandbox, with a reviewer's environment and no shell (`reproductions`; it fails:
the finding is upheld; it passes: dropped; `reviews.Outcome` reads the output: "fails" only when a
test failed, "passes" only when tests ran and none failed, anything else, a broken build, a
missing tool, no test matching, decides nothing and the arbiter takes it). A reproducer is a test command only (`go test`, `go
vet`, `cargo test`, `cargo clippy`, `just test`, `uv run pytest`, `npm test`), never an option
that runs a program of its own or a path outside the worktree (`reviews.ReproducerArgs`); a git
command is a quote, not a reproducer. One without, or whose reproducer could not run, gets one
fresh arbiter of the reviewer's provider (`reviews.kind = 'arbiter'`, at most one per finding,
`prompts/arbiter.txt`, input only the SPEC, the DIFF, the RULES, the finding and the dispute),
which answers upheld, dropped or spec_unclear. spec_unclear (or an arbiter that never answers)
goes to the owner, in one comment, who decides with `/uphold n`, `/drop n`, or `/spec <text>`
(the comment amends the issue; the findings waiting for it go back to the next round, their
dispute ended), written on the pull request or its issue (on a pull request only these and
`/review` are commands; an amendment is kept with the pull request's loop and read into every
later SPEC, wherever it was written, and its findings go back to the worker). A finding
disputed again after its one arbitration goes to the owner.
Evidence and the arbiter decide only an undecided finding (a late outcome never overrides the
owner); the owner may decide any. A dropped finding is never raised again. When no blocking
finding is left open, `changes-requested` is taken off and `review:clean` put on, but only when
the review stage itself asked for the changes (`review_loops.requested_at`, cleared when a push
answers it): the owner's own request is never taken back. The request is withdrawn also while a
fix or conflict round is under way: the round is left to end, none follows for the settled
findings, and `review:clean` is not put on then but by the review of the head. Settling every
finding also allows a review of the current head without a new commit, once any active round
ends. After a decision,
the worker is resumed only for a blocking finding that still needs an answer (unanswered, or a
dispute upheld), with none waiting for the owner and no dispute pending. A finding answered fixed
awaits review, so a late decision cannot request another fix for it. Decisions that came while
it was fixing are applied when its round ends, which never resumes it (that would loop).
A review waits while its pull request is busy (a fix or conflict round under way or asked for,
a dispute open) and does not hold up the others; a conflict round waits while the review runs.

*Loops (case 2).* At most 3 rounds per pull request (`review_loops`). Detectors, checked when a
round's review is posted: repetition (a finding answered fixed is verified still open), oscillation (a new
blocking finding within 5 lines of one fixed in an earlier round: a fix undone, or asked to be
undone), no progress (a round closing none of the open findings), and the rounds
running out. Any trip stops the loop: `review:stuck` on the pull request, the notice
`review-stuck-<repo>-<n>`, one comment for the owner with each open finding, the worker's
answer, the evidence and the arbiter's view, and no changes requested and no further automatic
rounds. The owner decides with the commands above; `/review` grants one more round.

*Verifying a re-quote.* A reviewer that does not find a fix quotes the finding again, so a round
that keeps a finding answered fixed decides nothing yet. Its review is posted, and one fresh
session of the reviewer's provider per such finding (`reviews.kind = 'verify'`,
`prompts/verifier.txt`) gets the SPEC, the DIFF at the reviewed head, the RULES, the finding and
the answer, and returns `still_open` with the file and line there, or `fixed`, which closes the
finding. Once the last has answered, the detectors run and what follows happens (a comment lists
the verdicts). A verification that ends without a verdict stops the loop for the owner. No round
is queued and no worker is resumed meanwhile.

*One more round.* No push may ever come, so `/review` never waits for one: its round reviews the
head as it is, or a newer one if pushed (`review_loops.review_current`), once its checks are
green. When a fix is owed (an open blocking finding the worker has not answered, or one upheld
since it answered), the worker is asked first (`changes-requested`) and the round follows the end
of that fix round, whatever it pushed; an unsuccessful one has its request dropped. When none is
owed, a request left over from an earlier round is dropped at once. On a loop with a waiting
review, `/review` asks the dispatcher to refresh that round on the current head without granting
another round. Waiting reviews follow newer heads even when no reviewer place is available.

*Reviewing again* (`coordinator review-again <repo> <pull> [all]`, on the owner's word: new rules, a
stronger model, a review that failed). A failed review is set aside and its head reviewed again.
Otherwise the review of the loop's last reviewed head is set aside and its round undone (never
while a review is under way, nor twice before its new review: a set-aside review newer than every
live posted one refuses it): the findings it raised are withdrawn (kept with their numbers, as the
posted review named them; neither open nor settled, so the new review may raise them again),
refused when one was answered, decided or judged (those stand); findings of earlier rounds stay
as they are, and one closed as fixed stays fixed;
the loop has one round less; a stop it caused is lifted. With `all`, every review of the pull
request is set aside, every finding withdrawn and the loop starts over (a review from scratch).
The labels come off (review:clean, review:stuck, and the changes asked for while still the review
stage's own, `review_loops.requested_by`). A set-aside review no longer reserves its head
(migration 0030), so the dispatcher reviews that head afresh; it re-reads the loop under its lock
when it queues, so a round is never queued on the state from before an undo.

*The merge gate* (`coordinator review-gate <repo> <pull>`, read-only, for a maintainer; also
what landing asks, below):
checks green on the current head; a posted review of exactly that head by the other provider,
clean or with every blocking finding settled since; every blocking finding fixed, dropped (by
evidence or the arbiter) or decided by the owner; the review loop not stopped; no changes
requested; no change under
`.github/`. Layer, scope and secrets are the review's checklist.

*Tested:* `internal/reviews` (the output's shape and proof; disputes by evidence, the arbiter and
the owner; each detector and `/review`; the gate), `internal/dispatch` (routing to the other
provider and waiting without it, budget, the notice; only green worker pull requests; a new head
supersedes; retries; a review session has no claim; disputes routed to a reproducer or an
arbiter), `internal/runner` (the fresh worktree; the Claude and Codex reviewer launches;
reproducers), `internal/mcpserver` (the endpoint's tokens and its one tool per kind).

**Landing.** The repositories file says per repository what the leader does with a worker's pull
request once the merge gate passes: `land` is `off` (the default), `merge` or `fast-forward`; any
other value is refused when the file is read. `fast-forward` also needs the `identity` (name and
email) every commit must carry; a public repository without one uses `public_identity`.
For example `{"full_name": "acme/shop", "land": "fast-forward", "identity": {"name": "acme",
"email": "1+acme@users.noreply.github.com"}}`. The coordinator's token needs write access to the
repository's contents, and the base branch's protection must let it merge or push.
`internal/prflow` (`Lander`, a leader part, a round a minute) looks at each claim in review whose
open pull request the worker login opened from a branch of the repository itself, outside a fix
round. It asks `reviews.Gate`, the function `review-gate` prints, and further leaves for a human a
pull request that targets another base than its review's.

*Through the outbox.* A pass records the intent, a `land` row on the pull request keyed by head
and method; nothing is written to GitHub before it commits. Delivering it looks at the base
first: a base that already has the head is never landed again, and after an unknown outcome that
is how the landing is recognised. It then asks the gate again and re-reads the head and base.
`merge` merges the pull request with a merge commit, only while its head is the reviewed one.
`fast-forward` moves the base branch to the head, never by force, only when the head contains the
base and the author and committer of every commit between them are exactly the identity; it is one
atomic `updateRefs` that also requires the pull request's branch to still point at that head. A
landing is recorded in a comment on the pull request with the gate's lines (in a public
repository only the conditions' names) and the landed commit. The write scope applies as to every
write; the dispatcher's switch does not (turn landing off with `land`).

*Behind the base.* Before recording a fast-forward intent, a passing gate whose head has
diverged from the base requests a merge-of-base fix round on the claim, once per reviewed
head. The dispatcher reuses its fix lifecycle and conflict prompt, preserving history.
After a clean review, a new two-parent merge whose first parent is the reviewed head and
whose second parent is in the reviewed base branch's history receives a merge-only review
of the delta. Its outcome is posted normally, but `review_loops.rounds` does not increase.
This remains possible after a clean final round; `/review` requests the same check without
resetting the loop. Findings still block the gate and obey the ordinary fix and stop rules.

*Left for a human.* What is not landed (the gate failing, the identity or the base refusing,
GitHub refusing) fires the notice `land-<owner>-<repo>-<pull>` with why, on the `dispatch` route,
once two rounds in a row found it; while its checks are pending, the head's review waits or runs,
or a fix round is under way, only once that has lasted an hour (counted from the leader's start at
the earliest). Landing therefore needs `notifier.alertmanager`. A refusal at delivery is the row's result, not a dead row. A gate or head that changed
between intent and delivery is judged again by a later round; the other refusals stand for that
head.

*Tested:* `internal/prflow` (each policy, a lost reply, each refusal, a head moved after the
review and after the intent), `internal/reviews` (each gate condition alone), `config`.

**The model policy.** `coordinator.dispatcher.models` is a table, read top to bottom:
provider, and optionally the issue's type and size, to a model and an effort (`default` leaves
the tool's own; `effort` one of the tool's levels). The issue's own Model field (the form's last
`### Model` answer; `_No response_` is none) wins when it names a model of the session's provider
(Claude's aliases and `claude-*`; Codex's `gpt-*`, `o<n>`, `codex-*`), with the effort of the
rule that matches the issue's type and size; a model of the other
provider, or a name outside letters, digits and `._:-` (it reaches a worker's command line, and
the field is free text), is ignored. No rule: the tool's default. `models.Record` stores the
choice on the session (`sessions.model`, `effort`, `model_from`: issue, policy or default;
migration 0018), so the ledger and the status page show what each session ran on. For example:
Claude bugs on `sonnet` at `medium` effort, other Claude work on `opus`, Codex on its default.
*Tests:* `TestChoose`, `TestCheck`, `TestField`, `TestRecord`, `TestExampleModels`.

**Two halves.** The coordinator cannot start workers itself: the logins (Claude's
claude.ai login, which Remote Control needs; Codex's), tmux and the Codex daemon are
the owner's, and the service runs as its own user with the home hidden. So the dispatcher
is split. The coordinator *decides* (`internal/dispatch`, a leader part, `coordinator.dispatcher`);
a **runner** *does* (`internal/runner`, `coordinator runner`, its own file `config/runner.json`),
running as the owner on the machine with the logins. They meet at one loopback endpoint of the service, `POST
/runner/v1/sync`, taken only from the runner agent's token (`dispatcher.runner`) and answered only
by the leader: the runner reports the outcome of the actions it took and what it sees of each
session it runs; the coordinator records both in one transaction guarded by the lease and answers
with the actions due (`dispatches`: start, end, cleanup; one of each per session; migration 0019)
and the sessions it does not know or has ended (orphans, which the runner stops). An action taken
and not reported for 5 minutes is handed out again; the runner's actions are idempotent (a start
it already did answers with its handle; a tmux session `coord-…-<session id>` it does not know,
left by a crash before it saved its state, is adopted and reported). A start whose session or
claim has ended before the runner took it is cancelled, never handed out. A session ended by
anything (a sweep, the ceiling, a release) is not **gone** until the runner says its process is
(`sessions.gone_at`, migration 0020): until then it holds its place (below), keeps its
worktree, and is asked to end. Off (`enabled: false`), the dispatcher starts nothing but still
watches, ends and cleans up what runs.
- **Places **: how many sessions run at once. Per repository the coordinator writes and per
  provider, the repositories file's `workers: {claude: n, codex: n}` (read as `tracker.github`
  `workers`; 2 for a provider a write
  repository does not name; 0 to 8); and on the machine in all, `dispatcher.max_sessions` (the machine's capacity
  for builds side by side, not a budget). Every dispatcher session not confirmed gone holds a place,
  fix rounds too (reviews and arbitrations hold a place of the repository's `reviewers` instead,
  1 per provider by default): in its claim's repository (the one it holds, or the last it held
  while it ends) or its review's, and one not yet given work in every repository. The budget
  decides above both, unchanged: over its routine limit a provider starts nothing anywhere, and
  with its usage unknown one session of it in all (`budget.Working` counts across repositories).
  The old global `workers.<provider>.concurrency` is gone (the file refuses it). One function
  (`dispatch.room`) says where a session fits; new work, resumed and paused work, fix rounds and
  reviews all ask it for their repository. The repositories file's positive integer `weight`
  (default 1) gives a repository its relative share of the machine. Before each admission,
  `room` ranks repositories by their deficit below that share of occupied plus available places,
  across providers and session kinds; equal deficits go to the repository waiting longest since
  its last admission (name order on the first tie). If shares are not whole places,
  unserved fractions carry forward across successful admissions and add to the deficit, so
  rounding cannot permanently exclude a repository even on a one-place machine. Waiting
  order and fractional credit are held by the dispatcher and reset on restart. The dispatcher
  tries the existing start paths in the selected repository. If none can start, it lends its share to the others for this round.
  No running session is stopped to enforce shares; ending sessions count until confirmed gone.
- **Touches **: the Task form's Touches (and `submit_task`'s `touches`) lists the paths or
  crate folders a change will touch, one per line or comma. A new session's `claim_next` is
  limited to the repositories with a place (`claims.Within`) and passes over an issue whose
  Touches overlap an open claim's in its repository (working, one paused for urgent work until
  its session is gone but never against the urgent issue it was paused for, in a fix round, or waiting in review until its pull request is merged or
  closed or the claim is released, a stopped review loop's too), checked again on the issue as locked for the claim:
  overlap is one path being the other or under it, by whole segments. An issue with none ("none",
  "n/a", empty; "all" too) is the whole repository: it waits until no claim is open there, and
  nothing starts beside it. Paused work resumes under the same rule; a fix round waits only for
  claims at work, since two pull requests in review would otherwise wait for each other. (a conflicting pull request back to its worker)
  stays the fallback. Urgent work asks for a place the same way; when it cannot start, the
  routine session of the agent in its way (Touches) is paused, or with every place there taken
  the one started last; the paused claim records that issue (`paused_for`, migration 0052) and its Touches never hold it; it waits only
  where it needs that session's place or budget, until it is gone; when no pause
  would let it start (its way blocked by another provider's work), it holds nothing else up.
  Repository names compare without case. Known limits: a session the owner starts by hand, or a
  worker that calls `claim_next` itself despite its prompt, is not limited; an issue with no
  Touches can still wait while disjoint issues keep the same repository busy: weighted places
  arbitrate between repositories, not between issues within one repository.
- **Starting** (when `dispatcher.enabled`; off until the owner's go-live): for
  each provider in `dispatcher.workers` with a place (above), the dispatcher commits a session (`started_by = dispatcher`, `starting`; intent before
  effect, §6), then claims for the provider's worker agent through `claim_next` (so the budget,
  the logins, the write scope and the assignment rules decide as for any agent), then chooses the
  model and queues the start: the claim's branch, the worktree `<repo name>-<issue>`, the
  remote-control name `<repo name>#<issue>`, the model and effort, and the worker's prompt (the
  claim is already made; heartbeat, `wrap_up`, `Closes #n`, never labels or the board). No work:
  the session row is removed. A crash after the claim and before the queueing is repaired next
  round; a session committed but never claimed (a crash in between) is removed after 3 minutes.
  A start that fails, or a session that dies by itself within 2 minutes of starting, pauses that
  provider for 30 minutes with a `warning` (`worker-paused-<provider>`): a broken tool, token or
  login would otherwise claim and give back one issue after another.
- **The runner's start** (Claude): it fetches the branch (not on GitHub yet: retried) and makes
  the worktree on it, writes the session's settings and MCP configuration (0600 files of its own),
  and starts `claude --session-id <the coordinator's session id> --remote-control "<repo>#<n>"
  [--model] [--effort] --dangerously-skip-permissions --settings … --strict-mcp-config
  --mcp-config … -- <prompt>` in a tmux session `coord-<worktree>-<id>`, the command given to
  tmux as arguments. The prompt is a 0600 file, since tmux limits a command's length: a fixed
  `/bin/sh` line reads it and execs `claude` (no value is part of the line; the `--` because
  `--mcp-config` takes several values and would take the prompt as one; a prompt over the 96 KiB
  budget is not passed itself, the argument tells the session to read the file), on the workers' own tmux server (runner.json
  `claude.tmux_socket`, `tmux -L <socket>`: apart from the owner's, whose
  `kill-server` would end them). The MCP configuration names the coordinator as the worker agent; the
  settings carry a SessionEnd hook (`coordinator runner-hook session-end`), a worker's also the
  hooks that mark a turn ended with background work left (below), and the worker's GitHub
  token as `GH_TOKEN`, with git made to use HTTPS through `gh` and SSH refused, since the
  checkouts' remotes are SSH with the owner's key. No token is ever on a command line.
  **This is a convention, not a boundary**: the worker runs as the owner
  with permissions skipped, so a worker that set out to (an issue written to lead it there) could
  undo the environment and use the owner's SSH key, `gh` login or the runner's own tokens. A real
  boundary is a Unix user of the workers' own with only the worker token, its own checkouts and
  logins; that is a change of the deployment.
- **The push check** (public repositories; `internal/runner/pushcheck.go`): either tool's
  session gets `core.hooksPath` in its environment, a folder the runner writes under its state
  folder. Its hooks hand on to the repository's own; `pre-push` first runs `coordinator
  runner-hook pre-push`, which refuses by what the commits being pushed hold (`git log` against
  the branches and tags `git ls-remote` names, never the remote-tracking refs, merges by their remerge diff; `scripts/leakscan.py`, built into the
  program). A convention like the rest of the environment: `--no-verify` skips it.
- **The runner's start** (Codex): a thread on the owner's app-server daemon, over
  its Unix socket (JSON-RPC over WebSocket, `github.com/coder/websocket`): `thread/start` in the
  worktree on the chosen model, with no approvals, and per-thread `config` that replaces the
  owner's `mcp_servers.coordinator` with the coordinator as the worker agent and sets the worker's
  GitHub environment for its commands (`shell_environment_policy.set`); then `thread/name/set`
  `<repo>#<n>` (the name the owner sees in the app) and `turn/start` with the prompt and effort.
  The tokens go over the socket, which only the owner can open. A thread already in the worktree
  under that name is adopted (a crash, a lost report); a start that fails after the thread exists
  archives it (a failed or unnamed one is never adopted). Alive while the daemon has the thread
  (`active` busy; `idle` or `notLoaded` idle); gone when archived (by the runner, or by the owner
  in the app: `notLoaded` and listed as archived), `systemError` (then archived), or unknown to
  the daemon (`thread not loaded`, `no rollout found`); a daemon that cannot be reached says
  nothing. Ending: `turn/interrupt` of a running turn (from `thread/turns/list`, newest first,
  without items), then `thread/archive`; a thread archived already is ended all the same. The
  `codex exec` fallback is not built: a daemon that is down fails the start, which
  pauses Codex with a notice.
- **Watching**: a session is alive while its tmux session is (the positive end signal is that it
  is gone; the hook says why; a tmux that cannot be asked says nothing), busy or idle by `claude
  agents --json`. That also says busy for a session whose turn has ended while a background
  command still runs, which may never end: a worker's `Stop` hook marks it when its
  `background_tasks` are not empty (`UserPromptSubmit` and `PreToolUse` unmark it), and a marked,
  busy session is reported `waiting` (migration 0055). Each report of a live
  session renews its working claim's lease (an outage longer than a lease costs no live work,
  §6) and records its activity. A session reported gone is ended; if its claim is still working,
  the dispatcher asks GitHub for an open pull request from its branch that closes the issue (the
  mirror may lag) and otherwise gives the issue back with a comment.
- **Ending**: when the session's claim has closed (merged, released, expired, taken back, stopped
  at the ceiling), or its pull request is open and it has been idle for `end_after` (5 minutes),
  the dispatcher queues `end`: the runner sends `/exit` (to the pane `=<tmux name>:`) and kills
  the tmux session after 60 s; an `end` the runner could not deliver is reported for a retry,
  never as done. It never types into a dialog: it captures the pane first, and a pane
  held at a dialog (or one it cannot read) is killed outright, logged, since Enter would pick the
  dialog's option (an announcement's "Apply (all models)" changes the owner's setting).
- **Dialogs **: Claude Code can hold a session at a dialog (folder trust, a one-time
  announcement with a menu, any question waiting for a key). `runner.Dialog` reads a captured
  pane: a dialog is Claude Code's key hint footer, segments `<key> to <action>` joined by ` · `
  ("↑↓ to navigate · Enter to confirm · Esc to skip for now"; Claude Code builds them from a key
  and a description, so the actions vary), among the last three non-blank lines (where a working
  or idle session has its input box and status lines; "esc to interrupt" is lowercase, and prose
  such as "Press Enter to …" or the same words in tool output higher up do not count); its title
  is the first line under the rule just above it (at most 12 lines up, else the footer: never a
  line of the session's own output). After `new-session` the runner watches the pane for 20 s
  (`StartWatch`), until the transcript is written: a dialog there ends the session and fails the
  start with `Claude Code is waiting at a dialog: <title>` (the session keeps the title,
  `sessions.dialog`, migration 0032; the claim goes back, and the provider pauses as for any
  failed start; a session it could not kill is not failed, which would give its worktree away,
  but watched as running at the dialog). While a session runs, every status captures its pane
  too and reports a dialog (`SessionReport.dialog`, cleared when gone; a pane that cannot be read
  says `dialog_unknown`, and the dialog last seen stands; a session being ended reports none). Either way the dispatcher's notice
  `worker-dialog-<repo>-<n>` (`reviewer-dialog-…` for a reviewer) fires at once, naming the
  dialog and the pane to attach to (instead of `worker-silent`), and for a failed start stays
  `pauseFor` (30 minutes) or until a later start of the same issue or review. Answering is the owner's: the runner never picks an option.
- **Cleaning up**: a session gone whose claim is closed gets `cleanup`: the runner removes the
  worktree, only while it is on the claim's branch (a later claim of the issue reuses the path).
  A claim in review keeps it (changes may be requested).
- **Workflow changes, pushed by a maintainer**: the worker token has no `workflow` scope, so
  GitHub refuses a worker's push that changes
  `.github/workflows`. The worker commits, does not push, and calls `handoff_push` (claim id,
  fence, its head's sha, its files from `git diff --no-renames --name-only`). The claim goes to `review` with
  no lease and no pull request, keeping `handoff_sha`/`handoff_at` (migration 0033), and the
  issue gets a comment and In Review. Its session ends like a review claim's (idle `end_after`), and its
  worktree and branch stay (an open claim is never cleaned up). The hand-off is refused when no
  file is under `.github/workflows/` (the worker pushes those itself), on a stale fence, for a
  claim handed off already, and while a pull request from the branch is open (a maintainer's would be
  a second one, and the commit could go unseen). The owner's `/release`, `/reject` and `/dup-of`
  end a handed-off claim as a working one (it has no pull request to close). The
  dispatcher's notice `worker-handoff-<repo>-<n>` asks a maintainer to run `coordinator handoff-push <repo>
  <n>` in the coordinator's checkout. That command re-checks in git that the branch is at the handed-off
  commit and changes a workflow against the base, pushes that commit to the branch as the owner,
  and opens the pull request (`Closes #n`, `Agent: <worker>` except in a public repository, a line saying a maintainer pushed it).
  prflow pairs it by branch as for a worker's own (`OpenPull` takes a handed-off claim with no
  pull request), and the claim goes on as usual: the review stage takes a maintainer's pull request,
  opened as the owner, as a worker's. The status page shows
  "Push (maintainer)". A fix round that touches workflows is not covered: its push fails and the
  round is abandoned as any other.
- **Changes requested **: a claim in review of a worker agent, in the write scope, whose
  issue has `changes-requested` and whose session is gone gets the same agent again, before any
  new work of that provider, within its budget (a fix counts as a session at work) and
  a place in its repository: a new session, the claim moved to it, started in the same worktree (kept while
  the claim is in review) with the **owner's** review in its prompt (only the owner's comments:
  anyone who can comment could otherwise write a worker's instructions; the reviews' summaries,
  the comments on lines and in the conversation, the newest whole within 12 kB; and where to
  read the rest). The dispatcher remembers the branch's head (`claims.fix_base_sha`, migration
  0021). The round is judged when its session is gone, or once its turn has ended for
  `end_after` (`idle` or `waiting`): when a commit made after the fix session started is the head
  and no blocking finding it owes is unanswered, the fix is pushed and the coordinator removes
  `changes-requested` (`fix_pushed_at`), with the dispatcher off too. Until then a round whose
  session is alive stays under way, and `held` on the claim says why once its turn is over. A round
  that ends without that (the session gone, its start failed) is abandoned (`fix_abandoned_at`,
  0022): the label stays. Another round starts only when GitHub's label events say the owner put
  the label back after the last round ended (a mirror snapshot older than the label's removal
  shows it too), and never while a removal is still owed. A fix round has the size's token
  ceiling of its own, counted from the claim's tokens when it began (`fix_tokens_from`): at it,
  the fix session is ended with a comment and the claim stays in review.
- **Idle**: a working session idle `idle_notice` (30 minutes) without a pull request, a fix
  round's session idle that long, or any session `waiting` that long, is a `warning` to the
  owner, naming its remote-control session to answer from the phone. A runner
  silent for 5 minutes while the dispatcher is on is a `warning` too (`runner-down`). Notices go
  by the route `dispatch`.
*Tests:* `TestStartsWithinConcurrency`, `TestPlacesPerRepository`, `TestMachineCap`, `TestTouchesOverlap`, `TestTouchesHeldInReview`,
`TestBudgetOverPlaces`, `TestUrgentOverlapPauses`, `TestUrgentBlockedByOthersPausesNothing`, `TestTouches`, `TestOverlap`, `TestTouchesSection`, `TestRepoWorkersAndMachineCap`, `TestIssueModelAndNoWork`, `TestGoneWithoutPullIsReleased`,
`TestGoneWithPullStays`, `TestEnds`, `TestStartFailures`, `TestRetakeAndRepeat`, `TestOrphans`, `TestHandoffNotice`, `TestHandoff`, `TestHandoffRefused`, `TestPushHandoff`, `TestPushHandoffRefused`,
`TestIdleNotice`, `TestAPIRefuses`, `TestSyncGuardedByTheLease`, `TestEndedButRunning`,
`TestStaleStartCancelled`, `TestPauseLeftoversOffAndRunnerDown`, `TestQuickDeathPauses`, `TestResumeReview`,
`TestFixRoundOfASessionStillAlive`, and for the
runner `TestRunnerStarts`, `TestRunnerStartRetries`, `TestRunnerReportsAndStops`, `TestRunnerAdopts`,
`TestClaudeStart`, `TestClaudeStatusAndStop`, `TestClaudeWaitingOnBackgroundWork`, `TestClaudeTmuxErrorsAndDiscover`, `TestDialog` (captured
panes: trust, autocompact, idle, busy), `TestClaudeStartMeetsDialog`, `TestClaudeStartWatchesUntilTheTranscript`,
`TestClaudeStopAtDialog`, `TestClaudeStartDialogNotEnded`, `TestDialogNotice`, `TestDialogAtStartNotice`, `TestClaudeStartMeetsRealDialog`
(`COORDINATOR_LIVE_DIALOG=1`: a real Claude Code at its trust dialog), `TestCodexStart`,
`TestCodexStartAdopts`, `TestCodexStartFailureArchives`, `TestCodexStatusAndStop`, `TestCodexDaemonDown`, and
`TestRunnerWindowHoldsDispatchedSessions` (step 3).
*End to end:* a test coordinator on its own schema, its dispatcher on and its write scope the
issues it creates, with a runner: it claims an `e2e-test` issue for the worker agent, the runner
makes the worktree and starts the session, the worker heartbeats, pushes with the worker token and
opens its pull request into a throwaway branch, the claim goes to review, the idle session is
ended, and the merge closes the claim and removes the worktree; the same for a Codex thread.

## Status page

One read-only page for the owner: what the coordinator holds now. It decides nothing and
has no actions.

- **Its own listener.** `server.status_listen` (e.g. `127.0.0.1:8538`; empty is off) is a second
  HTTP server in the same process. It serves only `GET /api/status` and the built page from
  `WEB_DIR` (the deployment sets it): `/` is its
  `index.html`, its assets beside it, nothing else (no directory listing, no other method, and
  never `/mcp`, `/runner/v1/sync` or `/healthz`, which stay on `server.listen`). Being a separate
  server, nothing added to the MCP mux can leak onto it.
- **Host and Origin.** The MCP server's check, generalised as `mcpserver.HostsOnly`:
  loopback names with the status port, plus the names in `server.status_hosts` (the front door's
  hostname, which a reverse proxy passes on unchanged), with any port or none and an `https`
  Origin. The coordinator holds no login of its own: put the page behind the proxy's login.
- **One snapshot.** `GET /api/status` is `internal/status.Read`: one repeatable-read, read-only
  transaction, so any instance answers, leader or not, and the figures agree with each other.
  It shows each provider's latest reading per window with the budget's limits, and the gate's
  own judgement (`budget.Policy.Evaluate`/`Allows`, `auth.Policy.Judge`), not a second copy of
  the rules; the open claims (repo#issue, agent, state, fence, age, lease, session, tokens); the
  dispatcher's sessions open or ended within a day; the outbox counts (pending, in flight,
  held "would write", dead) and the last five dead rows with their error; the mirror's cursors
  per repository (fresh within two poll intervals, as `claim_next` requires); `runner_syncs`;
  the leader lease; the dispatcher's flag and the owner's switch (`switches`, row `dispatcher`;
  a missing table or row is off); and the last ten `audit_log` entries.
- **No notices.** Notices are not stored: `notify.Incidents` keeps them in memory and the
  notifier holds them. The page shows the states they are made from (budget, logins, the
  outbox, the mirror, the runner) as a list of what needs a look, and the audit log.
- **The page** is `web/` (Vite, React, TypeScript, Tailwind with a fixed set of tokens, restyled by `server.status_theme`, the scheme following the device with the two-icon switch). It reads
  `/api/status` every 10 seconds; ages are from the database's clock. No charts: the snapshot has
  no history.

*Tested:* `internal/status` against the test database (the snapshot, the switch with and
without its table, the endpoint's JSON, and that only the page and the API are served);
`cmd/coordinator` (the listener answers its names and refuses others and `/mcp`); `internal/config`
(the listener's address and hostnames are checked).

## 10. Talking to it

**Notices.** What needs the owner goes to the notifier as notices of
`service=coordinator`: limits (`budget-*`,
`auth-*`), stale sessions and questions (`worker-idle-*`: a session idle without a pull request may
be waiting for an answer, which the owner gives from the phone), and the dispatcher's own
(`worker-paused-*`, `runner-down`); the deployment's runbook says what to do on each.

**The owner's approval for Todo.** Moving an issue from Backlog to Todo is the owner's
gate, given in two recorded ways. `submit_task`'s `ready` ({by: owner, via: planning session |
lead | split-ok, ref: a link to the owner's words}) creates the issue in Todo, comments whose
approval it was and where, and records a ready mark (`ready_marks`, migration 0034); only the
agents in `intake.ready_agents` may pass it (the identities of the maintainers who approve; a session
worked by hand under the same identity cannot be told apart), a human-only task may not, and `status: Todo` without it is refused (one way).
The owner's `/ready` moves a Backlog issue nobody holds to Todo with a ready mark and a reply;
said again it changes nothing; a closed, claimed, `who:human-only` or `needs-template` issue is
refused with the reason. On an issue already in Todo without an approval that counts, `/ready`
records one for the Status change the mirror shows, with no write, and for the issue's last
Status write if that sets Todo, so a write still on its way to the board keeps the approval;
`/urgent` writes no Status while an approved move is still to show, so it does not overtake that
move's write. An issue moved to Todo with a ready mark skips the grace for unassigned issues: a mark is bound to the Status write that makes the move
(`outbox_key`: the write, or the mirrored change `/ready` found in Todo, plus an earlier write of Todo) and counts for that move only, so a later move by hand or `/approve` keeps the
grace; it counts after the issue's last release, and only once every write of the coordinator on
the issue is delivered and mirrored and its intake is done (labels such as `who:human-only` and
blocker links show first). `claim_next` then takes it in its next round.
Any other move to Todo (`/approve`, by hand) keeps the grace. *Tests:* `TestReady`,
`TestReadyField`, `TestReadyFromAWorkerRefused`, `TestReadyTaskCreatedInTodo`, `TestReadySkipsTheGrace`,
`TestUrgentAfterReadySkipsTheGrace`, `TestReadyRestoresAnApprovalInTodo`,
`TestReadyInTodoBeforeAnEarlierWriteShows`, `TestReadyAfterAShownWriteMovesAgain`. Known limit: a move by hand within two
minutes after the approved move was delivered still counts as approved.

**The owner's commands.** A comment on an issue whose line is only `/<command>` (and its
argument) is a command: `/approve` (Backlog to Todo, when nobody holds the issue), `/ready`
(below), `/reject`
(closed as not planned, Done; a working claim is released and its session ended), `/assign
claude|codex` (the `owner:` label of that provider's worker agent, when nobody holds the
issue), `/release` (a working claim given back), `/dup-ok` (`possible-duplicate` removed),
`/dup-of #n` (closed, with "Duplicate of #n"), `/urgent` and `/split-ok` (below). A claim in review
is ended with its pull request, never by a command (the reply
says so). Lines in code blocks and quotes are examples; one closing command per comment. Only
the owner's issue comments count (`user.login`; never a marked one, never a pull request's), each
once (the poller's inbox by comment id: a command added by editing a comment is not seen), and
each comment is answered with one comment, a list, whose marker is looked for from the command's
own time (`Comment.Since`), so a lossy failover does not answer twice. The owner check is only as
good as the workers' separate GitHub identity. `internal/commands`; outbox kind
`issue_state`. *Tests:* `TestParse`, `TestOwnerOnly`, `TestCommandsAndTheClaim`, `TestClosing`,
`TestReplySinceItsCause`.

**Urgent work.** `/urgent` labels the issue `urgent` (from Backlog, with nobody on it,
also Todo); urgency comes only from the owner (the command, or the label by hand). An urgent
issue goes first in `claim_next` and may use the budget up to the urgent limit. When
`claim_next` would hand an agent an urgent issue now (`claims.UrgentWaiting`: its own rules,
budget gate, grace, mirror freshness, Prefers, write scope included) and every one of the
agent's places is taken, the dispatcher pauses one routine session, the one started last whose
session is running and not wrapping up: its claim stays open and working with `paused_at`
(migration 0026), its lease renewed every round (with the dispatcher off too), its worktree kept;
its session is asked to end. A paused claim is left alone by the release sweep, the ceiling and
`releaseEnded`, refuses its old session's heartbeat and release, and survives that session's
`end_session`; for the budget it is a session at work until that session is gone. One pause at a
time. While urgent work waits, the places freed go to new work (`claim_next` gives the urgent
issue first); once none waits (a claimed one no longer waits, though it still runs), paused claims resume before fix rounds and new work: a new session
of the same agent, the claim moved to it with a **new fence** (the paused session's token is no
good) and its activity clock restarted, in the same worktree, told that the work was paused
(`ResumePrompt`). A pull request opened meanwhile clears `paused_at`. A paused claim of an issue
taken out of the write scope waits, its lease kept, for the owner's `/release`. The pause takes the
claim and its session together and never waits for them (`skip locked`: heartbeat locks claim then
session, `end_session` the other way), so it is tried again next round rather than deadlock. The
paused session is marked ended at once: reported alive later (its end not delivered), it is an orphan
the runner stops. Two limits, accepted: while a provider's usage reading is unknown, the
one-session rule holds urgent work back too (`Decide` counts the session that would be paused),
so nothing is paused then; and an unassigned urgent issue either provider may take can pause a
session of each, the other resuming once it is claimed. *Tests:*
`TestUrgentPausesAndResumes`, `TestPausedResumesBesideUrgent`, `TestUrgentNotHeldByThePausedClaim`,
`TestSecondUrgentHeldByThePausedClaim`, `TestPausedProcessGone`, `TestUrgentInGracePausesNothing`, `TestUrgent`,
`TestPausedClaimRefusesItsSession`, `TestPausedClaimIsLeftAlone`, `TestCeilingLeavesPausedClaims`,
`TestDecideUnknownAllowsOneSession`.
**Split proposals.** An open issue of size L in Backlog or Todo, nobody on it, not
human-only, in the write scope, and with no sub-issues on GitHub yet (an L issue made through
intake has them; asked once per issue), gets a draft asked for (`split_proposals`, migrations 0036
to 0038; by a leader part). A model drafts text only, as a Unix user of its own
(the runner's `proposer.user`, run through `sudo -n -u`; the runner's file refuses a
proposer without one, or one that resolves to root or the owner, or a command that is not an
absolute path), and can do nothing else; at its timeout it gets SIGTERM, which sudo passes on; it reads none of the owner's files,
login or rules:
the runner, when it says in its sync that it can draft (it has a proposer and is not busy with
one) and while Claude's budget takes routine work, gets one draft, and runs it beside its rounds
(the sessions are reported meanwhile) as `claude -p --tools "" --strict-mcp-config` in an empty
folder: no built-in tools, no MCP servers, so it reads no file and runs nothing; the issue is in
the prompt as data. It sends back a JSON list of 2 to 6 sub-issues, each with a goal, a Done-when
checkbox (intake's own rule), size S or M and a type, each part within bounds and with no control
character, HTML comment or @mention (hidden text, the coordinator's markers, notifications). Drafts
are handed out only while the dispatcher is on, when one is due (Claude's budget is asked only
then), and for an issue still one to split. A usable draft is posted on the issue as a comment; an
unusable answer is asked for again, and after three, or three takes never answered, the proposal
fails, said on the issue. An error of the runner or the drafter (not logged in, a timeout, sudo)
spends no attempt and says nothing on the issue: it is taken again after ten minutes (each take
has its own number, `takes`, so a late report of an earlier take is ignored); an answer with no
JSON or one that fails the check spends one. Each report
is recorded in a savepoint of its own, so one the database refuses never fails the sync. A draft
for an issue no longer one to split is dropped unposted. The owner's `/split-ok`
approves it while the issue is still one to split (open, L, nobody on it, not human-only); the
leader part checks that again and then creates the sub-issues through intake (`Submit`, each in
Backlog with the issue as its parent, taking the parent's open blockers (and those the mirror
does not hold, unless known closed), Touches, Prefers and Layer
as they were at the approval (`split_proposals.inherit`, migration 0039), the request id derived from the proposal and the index, so
a retry or another leader gets the same issue back), and says which on the issue. Intake does not
compare a sub-issue with its parent or its siblings (they are alike by nature). Nothing is split
without `/split-ok`. (The draft is Claude's: Codex has no mode without tools.) *Tests:* `TestCheck`, `TestSplit`,
`TestSplitFails`, `TestSplitGuards`, `TestCheckRefusesHiddenText`, `TestSplitInherits`, `TestClaudeProposer`, `TestRunnerProposes`,
`TestSyncCarriesSplitDrafts`, `TestSplitOkWithoutProposal`, `TestSplitPartsAreNotDuplicatesOfTheirParent`,
`TestRunnerRefuses` (a proposer only as its own user). Until the owner has made the user and
logged its Claude Code in, a runner has no proposer and nothing is drafted.

**The daily digest.** A leader part (`internal/digest`, `coordinator.digest.at`, UTC) sends
once a day, from that time on, one notice on the route `notifier.alertmanager.routes.digest`: what merged in
the last 24 hours, the open issues labelled `blocked`, what is stale (claims with nothing for a
day, dispatcher sessions idle for an hour), the tokens counted for the claims at work by provider
and the model of their session, and each plan window's latest reading. A day is sent once: the
`digests` row (migration 0024) is written under the lease after the notifier took the notice (a
crash in between sends it twice, never not at all). The notice's incident is `daily-digest`,
ending an hour later, so the next day's is announced again. *Tests:* `TestDigest`.

### Duplicated code

Workers run in parallel and do not see each other's branches, so near-duplicates are caught at
three points. **Before work:** the worker prompt says to search `main` and the open PRs for
existing code, and the PR names it on a `Reused:` line. **At review:** the reviewer (its
prompt, item 6) asks whether the change adds what exists already. **In CI:** the job
`duplicates` runs `cmd/dupcheck`: `dupl` (pinned, run with `go run`, so no module
dependency) over the tree, keeping only findings whose own side is in a non-test file the PR adds
or changes, as warning annotations. It never fails a PR: findings exit 0, its own errors are
let pass.

**After merge: the weekly sweep.** `coordinator refactor-sweep` (a weekly timer of the deployment, which the
owner enables) runs on the runner's machine, where the checkouts are, one sweep at a time (a file lock: the weekly cap is checked and spent across transactions):
for each repository the coordinator writes with a checkout in the runner's file, it fetches,
refreshes `origin/HEAD`, reads it in a detached worktree of its own (removed after), and finds (`internal/refactor`)
near-duplicates (`dupl`'s ring of copies joined into groups, then tests, vendored, generated and
hidden code left out; the rule of three: three copies, or two of 30 lines or more) and functions over `max_lines` (e.g. 100), the longest first. Each finding has a fingerprint of its files and functions (not its
lines) and is filed once ever (`refactor_findings`, migration 0035), through intake as a maintainer's
agent with the configured duplicate thresholds, at most `per_week` (3) a week per repository (a
refusal by intake is not recorded and does not count: a later week may file it): a Task of size S, Type chore (the label
`type:refactor` would need a GitHub label first), Prefers any, in Backlog for the
owner's approval, behaviour-preserving (existing tests pass unchanged; tests that pin the behaviour
first where there are none), its places and the line `Refactor sweep fingerprint: <fp>` in its
Context, and its files as its Touches, so it never runs beside a claim on them. `claim_next`
keeps one sweep refactor in progress per repository (by that line; two claims of sweep issues in
one repository wait for each other on a lock). Its title and goal name the functions and files, so
that intake's duplicate check (title and goal) does not take two findings for one; similar ones
may still be flagged `possible-duplicate`. It is off unless
`coordinator.refactor_sweep.enabled`; `coordinator refactor-sweep dry-run` shows what it would file.
Intake's duplicate check still applies. *Tests:* `TestFind`, `TestTask`, `TestFileOnceAndCapped`,
`TestOneSweepRefactorAtATime`, `TestTouching` (cmd/dupcheck, on the shared `internal/dupl`).

## Extension points

Three rules keep the coordinator modular:

1. **Configuration by component.** The file has one section per component: `server`,
   `store.postgres` (URL variable, schema), `tracker.github` (API, token file, watched
   repositories, write scope, poll interval, board ids), `coordinator` (deployment id, the lease,
   claims, intake and duplicate thresholds, reconcile, sweeps, the budget, the dispatcher's model
   policy), `usage` (the
   readings' folder), `notifier.alertmanager`, and `runners.claude`, `runners.codex`
   as those are built. Every
   deployment-specific value (repositories, board ids, the owner, notifier routes, paths) lives
   only there, never in code. Secrets are not in the file; it names where they are (an
   environment variable, a file). Unknown keys are refused.
2. **The outside world behind small interfaces.** Each part that talks to something
   outside the coordinator and its tracker (the notifier, usage and quota readings, worker
   runners, wake-up signals) sits behind a small Go interface with our one implementation. No
   plugin system and no second implementation until one is needed.
3. **A capability contract for worker runners.** A runner must: start a session with a model and a
   prompt; give it a stable session id; report a **positive end signal** (the session finished,
   not merely went quiet); answer a liveness check; and may offer remote control. A command-line
   agent without a positive end signal is not supported. The coordinator never guesses that a
   session ended from silence or output.

## Build host (design, not built)

Every session's builds and the runner's sandboxed test command run on the coordinator's own
machine, so its cores, memory and disk bound the whole flow, and the sandbox keeps its build output
in memory (`runner.Sandboxed` puts `GOCACHE` and `CARGO_TARGET_DIR` on a tmpfs). A deployment with a
stronger second machine may send that work there. This section fixes how. Built so far, with nothing calling
it yet: slices 1 to 3 of [Implementation slices](#implementation-slices).

### Existing tools

| Tool | What it does | Why not |
|---|---|---|
| OpenSSH and rsync | run a command on another machine; copy a tree | **Used**, for transport and sync. Maintained, with timeouts, and nothing to run but `sshd`. |
| sccache (distributed), distcc, icecream | send single compile steps to other machines | Linking and tests stay local, and they cover only some compilers (distcc and icecream: C and C++; sccache also Rust, not Go). The tests are much of the load. |
| cargo-remote | rsync a Cargo project, build it over SSH | The same shape as this design, but Cargo only, with no sandbox, slots or fallback. |
| Remote execution of a build system (Bazel's Remote Execution API: Buildbarn, BuildBuddy) | run build actions on a cluster | Only for repositories built with such a build system. The coordinator works on any repository. |
| BuildKit remote builders | build container images remotely | Needs each repository's tests written as a container build, and access to the builder is broad. |
| Mutagen | keep two trees in sync continuously | A second daemon and session state; a one-way copy before each command is all that is needed. |
| outrun | run on a remote machine against the local filesystem | Gives the remote machine the local files, credentials among them. |
| A CI system's self-hosted runner | run jobs on a machine of one's own | Needs a registration credential on that machine and a pushed commit, not the working tree. |

So no tool does the whole job, and the parts that exist are used: `ssh` carries the commands,
`rsync` the files, `git` says which files make up a tree, `bwrap` isolates. What is ours is the glue
none of them has: choosing remote or local, the toolchain check, one folder per worktree, and
clean-up. It is part of the `coordinator` program, not a new service.

### What moves, and what stays

- **Moves:** the runner's sandboxed test command, which is the reproducer of a disputed finding
  (`execReproducer`; the merge gate itself runs no tests), and the builds and tests a worker or
  reviewer session starts through one command:
  `coordinator build -config <runner file> -- go test ./...`. The runner adds that line, with the
  real paths, to the first message of each session it starts; without a build host it adds nothing.
- **Stays:** the sessions, their editing tools, git, GitHub access, every login and token, the
  coordinator, its database and the runner. The host never calls back.
- One command, because a wrapper around `go` or `cargo` on `PATH` would send commands elsewhere
  without the session knowing, and would break those that need local state. A session may still run
  a tool directly; that builds locally, which is safe.
- First version: the command's first word is `go`, `cargo` or `just`. Anything else runs locally
  (`uv` and `npm` keep environments inside the tree that do not move between machines).
- **Where a command runs:** in the folder of the job's tree that matches the one the client was
  started in, inside the same sandbox. The request carries that folder relative to the worktree's
  root (and nothing at the root); the whole worktree is copied and scanned either way, and the
  toolchain check runs in that folder too. It must be a clean relative path to a real folder of the
  tree, reached through no link; otherwise the agent answers "folder" and the command runs locally.
  An agent from before the field refuses the request, which the client reports as `version`.
  `--out` paths stay relative to the worktree's root. A request whose folder is null or given
  twice is refused before anything is locked or copied.

### Transport and isolation

- **The host's side** is the same `coordinator` binary, `coordinator build-agent`, started over SSH
  once per command. It talks JSON on its input and output: it takes the job (a name and the argument
  list), takes its locks and answers, waits while the files are copied, then runs. No command line is
  assembled for a remote shell. The host needs `sshd`, `rsync` with its `rrsync` helper, `git`,
  `bwrap`, the toolchains and that binary; no daemon, no database, no configuration file.
- **SSH** is called with `-F /dev/null` (neither the user's nor the system's options apply, so no
  variable is passed on), `IdentitiesOnly`, `BatchMode`, strict host key checking against a
  configured file, and no agent or port forwarding.
- **Two keys, each restricted on the host.** Their private halves stay on the coordinator's machine,
  where a session, which runs as the runner's user, can read them. So in the host account's
  `authorized_keys` neither gives a login: each line has `restrict` (no terminal, no forwarding) and
  a forced command, which runs whatever the client asks for. One key may only copy, the other may
  only talk to the agent:

  ```text
  restrict,command="rrsync -munge -no-lock coordinator-builds/copy" ssh-ed25519 <copy key>
  restrict,command="coordinator build-agent -root coordinator-builds -slots 2 -max-disk-gb 100 -keep 72h" ssh-ed25519 <agent key>
  ```

  Two keys, because with one the forced command would have to take apart the command line the client
  asked for. The root and the host's limits are in that line, so a session cannot change them.
  `-no-lock` lets two jobs copy at once; `-munge` stores a symbolic link in a form that points
  nowhere, so a copied link cannot lead the copy key outside its folder. The account is still
  unprivileged, with no secret and no access back.
- **What the keys still allow.** No shell and no network from the host. But the keys do not tell one
  session from another: whoever holds them can read or change anything under `copy/` (other jobs'
  incoming and returned files, the shared dependencies), and can run a sandboxed command under any
  job's name, so in that job's folders. Keeping jobs apart from their callers would take a key issued
  per job, which the design leaves out: on its own machine a session, as the same user, can already
  change what those folders are copied from.
- **What is sent.** The files that `git ls-files --cached --others --exclude-standard` names in the
  worktree (so no `.git` and no ignored file; a deleted file is skipped), the argument list, and the
  dependencies below. The job's environment is built on the host, never copied from the session.
- **The guarantee.** The coordinator sends nothing of its own or of the session (no environment, no
  token, no login file, nothing outside the worktree but the dependencies below), and nothing its
  scanner recognises as a credential. What the scanner cannot recognise is the limit of the
  guarantee: a secret in a form no rule matches, inside an archive, or in a path the default rules
  skip (lock files and `node_modules`, for example) is sent.
- **The scan** comes first, before any connection: the argument list is part of the first message to
  the host, and the toolchain check there needs the copied tree. A command that is refused therefore
  costs no connection. The scanner is gitleaks, which the repository's checks already run, with its
  default rules and nothing added, on the coordinator's machine.
  - The client first copies the listed files into a folder of the job's own under the runner's
    `state_dir`. It scans and sends that copy, so an edit made in between cannot slip past.
  - By name, on every listed file: `.env` and `.env.*` (not those ending `.example`, `.sample` or
    `.template`), `.netrc`, `.npmrc`, `.pypirc`, `.git-credentials`, `credentials.json`,
    `credentials.toml`, `id_rsa`, `id_ecdsa`, `id_ed25519`, `*.pem`, `*.key`, `*.p12` and `*.pfx`.
    The scanner's rules go by content, so this short list is the coordinator's.
  - By content: the files that are new or changed (their bytes differ) since the last successful
    copy for that job, which for a job's first copy is all of them; and, every time, the argument
    list, the file names and the link targets.
  - The tree cannot switch the scan off. The configuration is given with `--config` (the default
    rules only), `--ignore-gitleaks-allow` is set, and the files lie one folder below the scanned
    one, so no `.gitleaks.toml` or `.gitleaksignore` of the repository is read.
  - A hit means **nothing is sent and the command runs locally**, with the reason `secret` and the
    file's path, "a file name" or "an argument", never the value. A scan error counts as a hit: no
    gitleaks, an exit code other than 0, or any warning (it skips a file it cannot read and still
    exits 0).
  - A repository that keeps something the scanner takes for a key, a made-up one in a test included,
    therefore always builds locally.
- **Layout**, under the agent's root inside the host account's home: what the copy key reaches,
  `copy/jobs/<worktree name>/{in,out}` and `copy/modules/{go,cargo}`, and what only the agent and its
  jobs reach, `jobs/<worktree name>/{tree,cache}`. A claim, a review and a reproduction each have
  their own worktree name, hence their own folders. `rsync -a --delete` brings `in` up to date, so
  only changes travel. For each command the agent makes `tree` anew from `in` with a local
  `rsync -a --munge-links`, which restores the links; `cache` (`GOCACHE`, `CARGO_TARGET_DIR`) stays.
- **File times are kept** by both copies (`-a` includes modification times), and `tree` has the same
  path for every command of a job. Cargo decides from those times what to rebuild, so without this
  the kept cache would be worth nothing: a second command on unchanged sources must rebuild nothing.
- **The sandbox** is the one of `runner.Sandboxed`, on the host: no network, the home folder empty
  but for the toolchains, and writable only the job's own `tree` and `cache` (on disk, not in
  memory). One job cannot read or change another's.
- **Memory and processors:** the agent sets no limit per job. The deployment sizes the host and
  `-slots` together, so that `slots` runs of the heaviest build and test fit in memory with room to
  spare. The setup guide says how: run that command alone on the host, note the peak of memory in
  use, and divide the memory left for jobs by it, rounding down. Processors are shared, which only
  slows jobs. A hard cap, if wanted, is the host's own (a limit on the account in its service
  manager). A job the host kills counts as a remote failure (see Fallback).
- **Dependencies.** Download new dependencies locally first (`go mod download` or `cargo fetch --locked`).
  The host has no network. Jobs share read-only copies of Go's module cache without `cache/vcs`
  and Cargo's `registry` under `copy/modules/`. These caches are copied without scanning and can
  include private packages. Cargo's home configuration, credentials and `git` folder never travel.
  - Before connecting, the client checks only the lock for the selected Cargo workspace.
    It uses the root manifest for a command started at the root without `--manifest-path`, and
    otherwise asks `cargo locate-project --workspace`, from the command's folder, which
    workspace owns the manifest. A `just` recipe can use several workspaces,
    so the client checks all locks and stages every workspace with a locked Git dependency.
    Go commands skip Cargo staging. A Git dependency in an ignored lock keeps the command local.
  - Run the local fetch without `--target` because metadata and vendoring need packages for
    every platform. Then `cargo metadata --frozen --all-features` locates the locked Git
    checkouts. Git reads the local configuration of both the checkout and its database. URL user
    information, unexpected settings (including credential helpers, tokens and `insteadOf`
    rewrites), or a checkout with links or nested repositories keep the command local. Cargo can
    follow links while vendoring.
  - The client uses `cargo vendor --frozen --versioned-dirs` so Cargo selects the package files
    without sending repository history or stored remote URLs. Only the Git packages go into
    `.cargo/build-sources` in the job's snapshot. Cargo's matching source replacements are added
    to the snapshot's Cargo configuration. Registry packages still use the shared cache. Neither
    the sources nor the replacements are installed in the worktree.
  - For each staged Git package, the client replaces `.cargo-checksum.json` with
    `{"files":{},"package":null}`. Git sources have no package checksum, and a file name
    beside its hash can look like a credential. The empty file map gives up Cargo's per-file
    check on the host. That check guards against accidental edits to vendored files, and the
    client has just made this copy for the job. The checksum file stays in the normal scan.
  - A local `cargo fetch --frozen` checks that the snapshot resolves with only the registry
    available in a temporary Cargo home. Missing sources, conflicting configuration or a failed
    check mean a local run before SSH. The normal name and content scan covers the final snapshot,
    including vendored code and generated configuration.
- **What comes back:** output as it is written, and the exit code, which the agent also writes to a
  result file. No result file means the host failed, which keeps a broken connection apart from a
  failing command. Files return only when named, `--out <path>` (repeatable): the agent puts those
  that are regular files into `out`, and the client accepts only relative paths inside the tree,
  never links, `.git` or a review's private folder. The host ran untrusted code, so nothing else is
  accepted from it. What a later step needs from Cargo's target folder is built locally.
- **Clean-up:** the runner's `cleanup` action, which removes a worktree, also has the agent
  remove its folders on the host, with a short time limit and no retry; a reproduction removes its
  own. At the start of a job the agent removes folders unused for `-keep`, so one missed while the host was away still goes.
- **Disk limit:** before a job the agent measures the root and removes the idle job folders used
  longest ago until it is under `-max-disk-gb` (GiB; the starting job's own folders go last).
  Still over: it answers "full" and the work runs locally. A running job can pass the limit, so a hard cap is a filesystem or quota of the
  deployment's own.

### Fallback

The work runs locally, as today, when the host is absent or cannot be trusted to give the same
answer, or when something may not be sent. It is decided before the command starts wherever
possible, and never queued.

- **A possible credential:** the scan above has a hit or fails.
- **Cargo:** a lock cannot be read or a Git dependency cannot safely be staged and resolved
  offline. The reason names the failed step, the workspace manifest and the local
  `cargo fetch --locked --manifest-path <manifest>` command. It identifies unsafe sources
  by host and omits URLs and tool diagnostics. A shared vendor failure lists all manifests
  passed to that invocation.
- **Absent:** SSH does not connect within `connect_timeout`, or a copy stalls (`rsync --timeout`).
- **Busy:** the agent holds `-slots` file locks and one per job folder, tried without waiting. None
  free: it answers "busy" at once.
- **Lost during a command:** SSH keepalives (`ServerAliveInterval`, `ServerAliveCountMax`) end a
  dead connection, and the command starts again locally. The agent ends its sandbox when its input
  closes, so nothing runs on unwatched.
- **Too long:** the whole remote attempt, copies included, has `max_duration`. Past it a session's
  command fails with exit code 124 and says so, rather than being run a second time unasked.
- **A different answer:** the copy has no `.git`, no network and possibly other system libraries, so
  a remote failure need not be the code's. A session can repeat the command with `--local`. A
  reproducer decides a dispute for good, so only a remote *pass* is accepted; anything else is run
  again locally and the local result counts. The local run gets its full time limit; both together
  stay under the hour after which the coordinator hands a reproduction out again.

The fallback runs the same argument list in the session's own environment (a reproducer: in the
local sandbox). No state remembers that the host is down: each command tries, and an absent host
costs it `connect_timeout`.

### The same toolchain

Before each command, both sides report the versions of what its first word needs, asked of the tools
in the tree, so that `go.mod` and `rust-toolchain.toml` apply: `go version` and `go env GOOS
GOARCH` for `go`; `cargo -V` and `rustc -vV` for `cargo`; all of these and `just --version` for
`just`. The strings must be equal. A difference, a missing tool or an error means local, with both
values in the log. Exact equality is simple and errs towards local; nothing is installed or switched
to make them match. A toolchain file can name a program of the tree's own, so a reproducer's local
version check runs inside the sandbox too, and
so does every version check on the host.

### Configuration, and what is shown

A `build_host` section in the runner's file, because the runner's machine is the one that connects.
Without the section the feature is off and nothing changes.

```json
"build_host": {
  "ssh": "build@build.example.com",
  "port": 22,
  "agent_identity_file": "~/.config/coordinator/build-agent-key",
  "copy_identity_file": "~/.config/coordinator/build-copy-key",
  "known_hosts_file": "~/.config/coordinator/build-known-hosts",
  "connect_timeout": "5s",
  "max_duration": "15m"
}
```

| Key | Meaning | Default |
| --- | --- | --- |
| `ssh` | the account and address, `user@host`, without a port | required |
| `port` | the port the host is reached at, a forwarded one included; a whole number from 1 to 65535 | `22` |
| `agent_identity_file` | the private key that may only talk to the agent | required |
| `copy_identity_file` | the private key that may only copy | required |
| `known_hosts_file` | the host's key, filed under this address and port | required |
| `connect_timeout` | how long a connection may take | `5s` |
| `max_duration` | how long a whole remote attempt may take | `15m` |

Both programs that connect get the port: the SSH call as `-p`, and `rsync` inside the SSH command
of its remote-shell option (`-e`). In the known-hosts file the entry for port 22 starts with the
address alone, and for any other port with `[address]:port`, as in
`[build.example.com]:2222 ssh-ed25519 <host key>`.

Unknown keys are refused, as elsewhere in the file. The root, the slots, the disk limit and how long folders are kept
are the host's, in the agent key's line above.

- **In the session's and the runner's log:** each command starts with one line, `build: on the build
  host` or `build: locally (busy)`; the reasons are `off`, `unsupported command`, `asked`, `absent`,
  `secret`, `cargo`, `busy`, `full`, `toolchain`, `lost` and, for a reproducer, `confirming`. For `secret`
  the log line also says where: `build: locally (secret: config/app.pem)`.
- **On the dashboard:** `coordinator build` appends each run (session, where, reason, duration, exit
  code) to a file in the runner's `state_dir`; the runner sends the new lines with its sync, as it
  does reproducer outcomes. The status page shows the last day's counts, remote and local by reason,
  and each session's last one, `secret` among the reasons. The command's text, the path a scan
  refused and the host's address are not sent.

### With a review's private folder

[Issue #68](https://github.com/white07S/coordinator-core/issues/68) keeps a reviewer's temporary
files and build output in a folder of its own inside the review's worktree
(`.coordinator-review-*`, with `TMPDIR`, `GOCACHE` and `CARGO_TARGET_DIR`). The two meet in one
rule: those variables and that folder are local. The folder is left out of the copy by name (it is
untracked but not ignored), and the host sets its own cache paths in the job's `cache`. A command
that falls back runs in the session's environment, so its output lands in the private folder, as
#68 wants. Removing the worktree removes the local folder and, as above, the host's.

### Open questions

- Should the toolchain check also compare the C compiler and system libraries (cgo, `-sys` crates)?
  Today's answer is no: a failure there is repeated locally.
- Tests that need a database or another service: local, until a deployment needs more.
- `uv` and `npm`, and more than one build host: not without a present need.
- Sessions are told to use the command, not made to. The dashboard's counts will show whether that
  is enough.

### Implementation slices

Each is one pull request, off by default until the slice that uses it:

1. `runner.Sandboxed` takes the writable cache folders as arguments (reproducers unchanged).
2. The `build_host` section, its checks (the port's range and default of 22 among them) and the
   README's rows, which say that the known-hosts entry is for the address and port.
3. `coordinator build-agent`: its flags, job folders, locks and slots, the toolchain report, the
   sandbox, the result file, the disk limit and the expiry of old folders.
4. `coordinator build`: the copies, the SSH calls, `--out`, `--local` and every fallback, with a test
   that the configured port reaches both the SSH call and the copy's remote shell, a test
   that a second Cargo command on unchanged sources rebuilds nothing, and tests of the scan: a
   credential file by name, a token in a changed source file and a token in an argument each send
   nothing and run locally; a clean tree is sent; an unchanged file that was scanned before is not
   scanned again; a missing scanner or an unreadable file counts as a hit; and a `.gitleaksignore`
   in the tree changes nothing.
5. Reproducers use it, accepting only a remote pass.
6. The runner tells sessions the command and removes a job's folder at clean-up.
7. The run records, their migration and the status page.
8. A guide for setting up a host: the two `authorized_keys` lines, how to size the slots, and the
   security model's paragraph.

## What v1 leaves out

A second instance is designed for (leader lease) but not run. Webhooks, embeddings and harnesses
other than Claude Code and Codex are out. Fencing cannot stop a worker's own git push; the
dispatcher ending the session and the branch check cover it. Workers share the owner's Unix user
(section 4). One outbox worker, not several.
