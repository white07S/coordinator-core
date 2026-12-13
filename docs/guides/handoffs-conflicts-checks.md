# Hand-offs, conflicts and failed checks

Once a worker opens its pull request, its claim is **in review** and its session ends after
`coordinator.dispatcher.end_after` of idleness (5 minutes by default). The worktree and branch
stay. These situations can bring the same worker back to the claim or need your attention.

| Situation | What triggers it | What the coordinator does | Notice | Status page |
|---|---|---|---|---|
| Workflow hand-off | the worker's commit changes `.github/workflows/` | the worker calls `handoff_push`; you push it | `worker-handoff-<repo>-<issue>`, at once | `Push (maintainer)` |
| Changes requested | the label `changes-requested` on the issue | a fix round: the same worker, with the owner's review | none of its own | `Fixing #<pull>` |
| Conflict with the base | GitHub reports the pull request as conflicting | a conflict round | `worker-conflict-<repo>-<issue>`, after 30 minutes | `Conflict #<pull>`, `Resolving #<pull>` |
| Behind the base without a conflict | a cleanly reviewed head lacks commits from the base and `merge_base` is enabled | a merge-of-base round | a comment on the pull request | `Review #<pull>` |
| Failed checks | the checks on the branch's head fail | a checks round, at most 2 per claim | `worker-checks-<repo>-<issue>`, after 30 minutes | `Checks red #<pull>`, `Fixing checks #<pull>` |

In an incident name, `<repo>` is `owner/name` with the `/` replaced by `-`, and `<issue>` is the
issue's number, not the pull request's: `worker-conflict-acme-shop-12` is about issue
`acme/shop#12`. Every notice is described in [Commands and notices](commands-and-notices.md).

Rounds start only while the dispatcher starts sessions: `coordinator.dispatcher.enabled` is
`true` **and** the run-time switch is on (`coordinator go-live on`; `coordinator dispatcher off`
turns it off). With the dispatcher off, the coordinator still looks for conflicts and failed
checks and still sends the notices, so a stopped dispatcher does not hide a broken pull request.

A round is an ordinary worker session: it needs a free place in its repository
(`tracker.github.workers`, `coordinator.dispatcher.max_sessions`) and its provider's routine
budget, like any other work. The mechanism, with its tests, is in
[DESIGN.md §9](../DESIGN.md#9-the-dispatcher).

## How a round for requested changes ends

It is judged when its session ends, or, with the session still alive, once its turn has been over
for `coordinator.dispatcher.end_after` (5 minutes) and the branch has a new head
([a session that stays after its turn](#a-session-that-stays-after-its-turn)).

| What happened | `changes-requested` | Then |
|---|---|---|
| a new head, your own label | removed | the head is reviewed; a finding left unanswered is that review's |
| a new head, the review stage's request, every finding answered | removed | the head is reviewed |
| a new head, the review stage's request, a finding unanswered | stays | no further round for the same label |
| no new head | stays | no further round until the label is put on again; a head pushed later is reviewed ([review stage](review-stage.md#how-answered-findings-are-verified)) |

A new request is not the same label: a review that asks for changes, or your decision on a
finding, still starts a round.

### A session that stays after its turn

A Claude Code session whose turn has ended stays alive while a background command or agent it
started is still running, and a command that can never end keeps it alive for good (a
`pgrep -f <text>` wait in a shell whose own command line contains that text finds itself;
workers are told not to write one). `claude agents` calls such a session busy, so the worker's
`Stop` hook marks it, and the coordinator records it as `waiting` until it takes a turn up again.

A round for requested changes whose session has been `idle` or `waiting` for `end_after` is
judged as done as soon as it has pushed and every finding it owes is answered: the label is
removed and the new head reviewed. With nothing pushed, or a finding unanswered, the round stays
under way, and the claim shows `Changes held`, naming the session: open it and let it finish, or
end it; the round is then judged like any other. After `idle_notice` (30 minutes)
`worker-idle-<repo>-<issue>` names the session too. The same notice fires for a session `waiting`
that long outside a round, for example one that left a command running after opening its pull
request.

A `waiting` session is left as it is. An `idle` one in review is ended after `end_after`, as
before, so its round is then judged as one whose session is gone.

## A round whose cause is gone

A round can be owed for a while: the dispatcher is off, there is no budget or no free place. By
then its cause may be gone, because someone merged the base or fixed the branch by hand, or you
dropped the finding. So each round checks its cause again, and none starts when:

| Round | Not started when |
|---|---|
| conflict | the pull request no longer conflicts with its base (while GitHub has not computed that yet, the round waits) |
| changes requested by the review stage | no blocking finding is open or waits for you. The coordinator removes its `changes-requested`. A `changes-requested` you put on yourself is not affected |
| failed checks | the checks on the branch's head are green |

The claim stays in review, with no session. The status page shows `Review #<pull>`, and hovering
over it says why the round was not started (`skipped` in `/api/status`: `conflict`, `findings` or
`checks`). This is cleared when a round next starts.

## The workflow-file hand-off

The workers' GitHub token has no `workflow` scope, so GitHub refuses a push that changes a file
under `.github/workflows/`. Instead of failing, the worker hands the commit to a maintainer.

**What the worker does.** It commits, does not push, and calls the MCP tool `handoff_push` with
its `claim_id`, `fence`, a `request_id`, the full 40-character `commit` sha of its branch's head,
and the `files` its branch changes against the base (`git diff --no-renames --name-only
origin/main...HEAD`, with the pull request's base for `main`). The call is refused:

- when none of the files is under `.github/workflows/` (the worker pushes those itself);
- on a stale fence, or for a claim handed off already;
- while a pull request from the branch is open, unless the caller is a fix round's session (see
  below): a first hand-off would make a second pull request.

**What the coordinator does.** The claim goes to review with no lease and no pull request, and
keeps the commit. The issue gets a comment and Status In Review. The session ends like a review
claim's; the worktree and the branch stay. The notice `worker-handoff-<repo>-<issue>` fires at
once and lasts until the pull request is open.

**In a fix round.** A fix round's session (the claim is in review, with an open pull request)
hands off the same way. The claim keeps the commit and records that it waits for a push; the
pull request gets a comment, and Status and the claim's state do not change. The notice
`worker-handoff-<repo>-<issue>` fires at once and lasts until the pull request's branch contains
that commit (its head is the commit or descends from it, so a merge of the base on top does not keep it waiting). `coordinator handoff-push` pushes the commit to that branch, with the same checks,
and opens no second pull request. When the round was judged before the push (its session ended,
so it was abandoned as unpushed and `changes-requested` stayed), the push of the handed-off
commit is taken as the round's own: the round ends as pushed, the coordinator removes
`changes-requested`, and the review runs; no label has to be changed by hand.

**What you do.** Read the commit first: a workflow runs in CI with the repository's secrets, and
the command below checks where the commit is, not what it does. Then, on the runner's machine, in
the directory where the runner's file is at `config/runner.json` (the command reads the checkout's
path from it) and with the service's configuration (`-config`, or `CONFIG_FILE`):

```sh
coordinator handoff-push acme/shop 12
```

It checks in git that the local branch in the runner's checkout is at the handed-off commit,
fetches `origin`, and checks that the commit changes something under `.github/workflows/` against
the default branch (`origin/HEAD`). It then pushes exactly that commit to the branch, with your
git credentials, and opens the pull request with `gh`: `Closes #12`, an `Agent: <worker>` line
(left out in a public repository), a line saying that a maintainer pushed it, and the list of
commits. It prints the pull request's URL.

From there the claim goes on as usual: the pull request is paired with the claim by its branch,
the review stage reviews it as a worker's, and the notice ends. `coordinator review-gate` always
reports its check "no CI files" as failed for such a pull request, since it changes `.github/`:
merging it is your decision.

**When it fails.**

| Message | Meaning |
|---|---|
| `has no commit waiting for a maintainer's push` | no open claim of that issue is handed off (or its pull request is open already) |
| `the runner has no checkout of acme/shop` | the runner's `checkouts` does not name the repository |
| `the branch … is at …, not at the handed-off commit …` | the branch moved after the hand-off: ask the worker, or push by hand |
| `… changes nothing under .github/workflows/ …` | nothing to hand off: the worker can push it itself |

To drop the work instead, `/release`, `/reject` or `/dup-of #n` on the issue end a handed-off
claim as they end a working one (it has no pull request to close).

**Not covered:** a fix, conflict or checks round whose commit touches `.github/workflows/`. Its
push fails, and the round is abandoned like any other that does not push.

## A refused push to a public repository

A branch of a public repository is public as soon as it is pushed, so the push is checked before
it leaves the runner's machine. In a session for a public repository the runner puts git hooks in
front of the repository's own (through `core.hooksPath`, set in the session's environment; the
repository's hooks still run). The `pre-push` hook asks the remote where its branches and tags
are (fetching what is missing), looks at the commits it does not have yet, one by one, never at
the working tree, and refuses the push when they hold:

- an added path with a folder matching `target*` or `node_modules`, or a file name matching
  `*.o`, `*.rlib` or `*.rmeta` (so `src/target.rs` and a folder `foo.o/` pass);
- an added path with any part, folder or file name, matching a pattern of
  `push_check.build_output`;
- an added or changed file over `push_check.max_file_bytes` (by default 5 MiB);
- anything `scripts/leakscan.py` refuses: a word of the deny-list in a file, a path, a branch or
  tag name or a commit message, a tool or session trailer, a tool as author.

It also refuses when it cannot decide (no Python 3, a named deny-list that is missing, a merge of
more than two commits). The refusal names the paths or commits, never the private text. The same
check runs before `coordinator handoff-push` pushes a handed-off commit.

**What to do.** The worker is told to remove the named files from the commits that are not pushed
yet and push again. Rewriting those commits is needed: deleting a file in a new commit still
publishes it. Nothing already pushed is touched. The built-in build-output names above cannot be
switched off: a new file or folder that is no build output but matches one (a source folder
`targets/`) needs another name, or a maintainer's push. The size limit is `push_check` in the runner's file; a change takes
effect at the next session the runner starts.

The check catches mistakes. A session that runs `git push --no-verify` or changes its own
environment skips it, so keep your CI's leak check as well.

## Changes requested

A claim in review whose issue carries the label `changes-requested` gets the same worker agent
again. The label is yours to put on; the review stage also puts it on when its review asks for
changes ([The review stage](review-stage.md)). A pull request review with "Request changes" does
not count: only the label does. A label already on the issue when the claim enters review counts;
one put on a claim that has no pull request yet does nothing.

A round starts when the claim is in the write scope, its pull request is known, its session is
gone, no other round runs on it, and no removal of the label is still on its way to GitHub. The
dispatcher then starts a new session of the same agent, moves the claim to it (the claim keeps
its fence), and starts it in the same worktree on the same branch. Its prompt holds the owner's review only:
the owner's review summaries, comments on lines and in the conversation, the newest whole within
12 kB, and the `gh` commands to read the rest. Anyone else's comments are left out, since anyone
who can comment could otherwise write a worker's instructions. The worker answers the review
stage's numbered findings with the MCP tool `answer_findings`.

**How a round ends.**

- **Done:** when the session has ended (or [has stayed after its turn](#a-session-that-stays-after-its-turn) for `end_after`), a commit made after it started is the branch's head and
  every open blocking finding is answered (fixed, or disputed and not overruled), the coordinator removes
  `changes-requested`, and the new head can be reviewed. This happens with the dispatcher off too.
- **Abandoned:** the session ended without both (or its start failed). The label stays, the claim
  records why, and the status page shows `Changes waiting #<pull>` with that reason.
  Another round starts only when GitHub's label events show the label put on again after the
  round ended: take it off and put it on again.
- **Ceiling:** with `coordinator.ceiling` set, a fix round has its own token ceiling for the
  issue's size, counted from when it began. At it, the session is ended with a comment and the
  claim stays in review.

There is no notice for a waiting fix round; the review stage's notices (`review-stuck-…`) cover a
review loop that stopped. The status page shows `Fixing #<pull>` while a round runs, and
`Review #<pull>` otherwise.

## Conflicts with the base

When another merge puts a worker's pull request in conflict with its base, the worker is resumed
to resolve it, with no label.

**Detection.** For each open claim in review whose session is gone and that no round is fixing,
the dispatcher asks GitHub at most every 5 minutes. A `mergeable_state` of `dirty` is a conflict;
`unknown` (GitHub computes it lazily) waits for the next check. The coordinator records when the
conflict was first seen.

**The round.** Just before it starts, the dispatcher asks GitHub again whether the pull request
conflicts ([a round whose cause is gone](#a-round-whose-cause-is-gone)). The same agent, its worktree and branch, with a prompt to read the pull request's
base branch (never assuming `main`), merge it in, resolve each conflict keeping both sides'
intent, build and test, and push. It never rebases or force-pushes.

Whenever the worker merges the base, including during a fix round, it gives the merge commit
an explicit subject in the repository's commit format, never Git's default. For a public
repository, use `<area>: merge main` with the actual base branch name and say what the resolution
kept, for example `docs: merge main, keep both changelog entries`. Private repositories keep
the issue prefix, for example `#7: merge main`.

A conflict round starts only:

- when no changes are requested (that round goes first, and its prompt also says to merge the
  base when the pull request conflicts);
- when GitHub has said `dirty` since the last push of any round;
- for a conflict first seen after the last conflict round ended, so a round that did not resolve
  it does not loop;
- while the pull request's independent review is not running.

The round ends when the branch moves (GitHub is then asked again at once) or when its session
ends without that (abandoned).

**The notice.** `worker-conflict-<repo>-<issue>` fires when the conflict has lasted 30 minutes and
no round's session is running: the dispatcher is off, there is no budget, or a round ended
without resolving it. It ends when the conflict is gone or the pull request is closed or merged.
Resolve it on the branch by hand (merge the base, push), or close the pull request.

The status page shows `Conflict #<pull>` while it waits and `Resolving #<pull>` while a round
runs.

### Behind the base without a conflict

If you fast-forward pull requests yourself, set `"merge_base": true` on the repository in
the [repositories file](../../examples/github.json). For example, with `"land": "off"` and
`"merge_base": true`, the dispatcher keeps the reviewed branch up to date and leaves landing
to you. The default is `false` because the coordinator cannot tell how you land changes outside
it. Conflict rounds and requests from the built-in fast-forward landing gate work either way.

At the conflict check, the dispatcher compares the base with the last cleanly reviewed head if
the pull request still has that head and targets the same branch. This works even when branch
protection reports `blocked`. If the two have diverged and GitHub confirms there is no conflict,
the dispatcher requests the same merge-of-base round as the landing gate; a head the base
already contains gets no request. The request comment says that the round starts when the
dispatcher next runs and that the merge is reviewed as a merge only. Requested changes go first.
The round waits for the claim's session and any pending review to finish, and runs at most once
per head. Before starting, the dispatcher checks again that the reviewed head and target branch
still match and that the review is clean.

After checks pass, a single merge of the base onto that reviewed head gets a merge-only
review. It spends no review round, even at the round limit.

## Checks that fail after the worker ended

The review stage waits for green checks, so a pull request whose checks fail after its session
ended (a test that fails only on CI, a check added on the base) would otherwise never move.

**Detection.** For each open claim in review whose session is gone and that no round is fixing,
the dispatcher reads the checks of the branch's head at most every 5 minutes and records when it
first saw red on that head. A new head is new evidence. A rerun on the same head (pending) keeps
the record, so a flapping check neither earns another round nor restarts the notice's clock.
Green clears it, and so does every push of any round.

**The round.** The same agent, its worktree and branch, with the failed checks as GitHub reports
them, given as data: at most 10, each name and title on one line, links only as https, a summary
cut to 12 lines, about 8 kB in all. The worker reads the logs and finds the cause. If its change
causes it, it fixes it (a test that depends on its environment is made independent of it, never
weaker) and pushes; if not (a flaky job, a broken base), it changes nothing and says why.

A checks round starts only when no changes are requested, no conflict is on record, the red was
first seen after the last checks round ended, and the pull request's independent review is not
running. Just before it starts, it reads again that the pull request is open and that its head
is the red one and still failing. **A claim gets at most 2 checks rounds**; a round whose session
never started gives its turn back. The round ends when the branch moves (the checks are read
again at once, on the new head) or when its session ends without that.

**The notice.** `worker-checks-<repo>-<issue>` fires when the checks have been red for 30
minutes and no round's session is running; its text says how many rounds were used. It ends when
the checks are green or the claim closes. Fix the checks on the branch by hand, rerun a flaky
check, or close the pull request.

The status page shows `Checks red #<pull>` while it waits and `Fixing checks #<pull>` while a
round runs.

## The order among them

Every dispatcher round (every `coordinator.dispatcher.interval`, 30 seconds by default) goes
through each provider in turn. When an urgent issue waits for a place, a routine session is
paused first and the freed places go to new work. Otherwise:

1. claims paused for urgent work resume;
2. fix rounds, oldest activity first within each kind: **changes requested**, then
   **conflicts**, then **failed checks**, then **merges of the base**;
3. independent reviews of the other provider's pull requests;
4. new work.

On one claim, only one round runs at a time, and the conditions above set the precedence:
requested changes go before a conflict, and a conflict on record goes before failed checks.
Conflict and checks rounds wait while the pull request's independent review runs; a review
waits while a round runs or is due, and waits for green checks.

A hand-off comes before all of these: it happens while the claim has no pull request, and every
round needs one.

## What the status page shows

A claim's chip, in this order of precedence (the first that applies is shown):

| Chip | Meaning |
|---|---|
| `Working` | the claim is being worked, no pull request yet (also while paused for urgent work) |
| `Push (maintainer)` | a hand-off waits for `coordinator handoff-push` |
| `Resolving #<pull>` | a conflict round runs |
| `Fixing #<pull>` | a changes-requested round runs |
| `Changes waiting #<pull>` | a changes-requested round did not start, or ended without a new head or with a finding unanswered |
| `Fixing checks #<pull>` | a checks round runs |
| `Conflict #<pull>` | the pull request conflicts with its base; no round runs |
| `Checks red #<pull>` | the checks failed on the head; no round runs |
| `Review #<pull>` | in review, nothing of the above. Hovering says so when a round was not started because its cause was gone |

Hovering over `Conflict` or `Checks red` shows since when. The page is read-only; see
[DESIGN.md, Status page](../DESIGN.md#status-page).
