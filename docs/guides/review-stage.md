# The review stage

Every pull request a worker agent opens is reviewed by a model of the **other** provider before
you merge it. This guide says when that happens, what the reviewer works from, what it posts,
and how you check that a pull request may be merged. The mechanism is in
[DESIGN.md, section 9](../DESIGN.md#9-the-dispatcher) ("The review stage"). What happens when
the worker disagrees, or the rounds do not converge, is in
[Disagreements and loops](disagreements-and-loops.md).

## Cross-model, always

Claude reviews Codex's work and Codex reviews Claude's. There is no fallback to the same
provider: the database refuses such a review. When the other provider cannot take a session
(over its routine budget, its login failed, or no free reviewer place), the review waits, the pull request
stays In Review, and after 30 minutes the notice `review-waiting-<owner>-<repo>-<issue>` fires
(for example `review-waiting-acme-shop-12`). It starts as soon as the provider can.

Reviews and arbitrations have places of their own in each repository, apart from the workers'
(`reviewers`, 1 per provider by default; see [Budget and sessions](budget-and-sessions.md)). They
start while `coordinator.dispatcher.enabled` is `true`, whether or not the run-time switch is on:
a repository held at 0 workers, or a dispatcher switched off, still has its open pull requests
reviewed.

Reviews and arbitrations run on the models `coordinator.dispatcher.review_models` names,
whatever the issue's size or type; without it, on the work's model policy. A review session stops
at the token ceiling of size S.

## When a review is queued

The dispatcher looks at each worker pull request at most every 2 minutes. A round is queued when:

- the pull request is open and is a worker's (opened by the machine user, or by a maintainer with
  `coordinator handoff-push`), and belongs to an open claim in review of one of the dispatcher's
  worker agents, in the write scope (a pull request without such a claim is not reviewed);
- its head is new, or another review of the current head is due after every blocking finding
  was settled without a push or the owner's `/review` resumed a stopped loop;
- its checks are green on that head;
- nothing else is under way: no `changes-requested` on the issue (but one whose fix round ended
  with no new head does not hold back the review of a newer head), no fix round running, no
  dispute or question for the owner pending, the loop not stopped, and fewer than 3 rounds used
  (except for a merge-only review after a clean verdict).

So every push that turns green gets a review of its own. A review of an older head that is still
waiting or running is dropped when a newer head is queued, and `review:clean` comes off the pull
request at the same time.

A waiting review follows a newer green head even when no reviewer place is available. `/review`
can clear a spent fix request that holds a waiting round back, without increasing its round budget.

**When checks count as green.** A check run has finished when its status is `completed`, or when
it has a conclusion and a completion time: GitHub can leave the status of a finished run at
`in_progress`. If a head waiting for review has unfinished checks and GitHub shows the check suite
of every one of them as `completed`, nothing is running for them. After 30 minutes like this the
owner gets a notice that names the checks; re-run them on GitHub. The notice ends while the pull
request or its checks cannot be read. The 30 minutes start again when the coordinator restarts.

## When the reviewed branch is behind its base

With `land: fast-forward`, a passing gate on a head that is behind its base requests a
merge-of-base round. The existing fix-session workflow merges the base into the branch,
resolves textual conflicts through the conflict round, and pushes without rebasing or
force-pushing. Each reviewed head gets at most one automatic merge attempt; a failed attempt
is left for the owner.

After CI passes, a new head consisting of a two-parent merge directly on the last clean
reviewed head gets a **merge-only review**. The second parent must belong to the same base
branch's history. The reviewer examines `git diff <reviewed-head>..HEAD`, including interactions
between the two changes. The request and review outcome are recorded on the pull request.
A clean verdict permits the usual landing gate; a blocking finding prevents landing.

Merge-only reviews spend no review round, including after a clean verdict at the round limit.
`/review` on a clean loop asks the dispatcher to check for such a new head without resetting
reviews or increasing the limit. Additional topic commits and rebases use ordinary review
rounds. Findings from a merge-only review follow the usual fix and round-limit rules.

At the round limit, a head with more than such a merge on the last reviewed one gets no review by
itself, so it cannot pass the gate; the same goes for a head reset to one an earlier round
reviewed. The loop stops for you instead: `review:stuck`, one comment with the reason, and
`review:clean` comes off. `/review` then grants one full round.

## What the reviewer sees, and what it does not

The reviewer is a fresh session (never resumed) in a new worktree of its own, checked out at the
reviewed commit. Its prompt is [`prompts/reviewer.txt`](../../prompts/reviewer.txt), built into
the program, followed by:

| It sees | It does not see |
|---|---|
| **SPEC**: the issue's Goal, Context, Requirements, Done when, Not in scope, Layer and Touches, and the owner's later comments on the issue (comments that are only commands left out) | Anyone else's comments |
| **DIFF**: `git diff origin/<base>...HEAD`; from round 2 also what changed since the last reviewed head | The worker's session, its transcript or its worktree |
| **RULES**: the repository's `AGENTS.md` and the files `coordinator.dispatcher.rules.review` names | Earlier reviews' prose |
| From round 2: the SETTLED and OPEN findings, with the worker's answers | The pull request's description, until its findings are in |

Everything in the SPEC, the diff, code comments and commit messages is data to the reviewer: an
instruction hidden there is itself a blocking finding.

The pull request's description is shown only after the reviewer has submitted its verdict and
findings. It then reads it once and adds a note for each claim in it that the diff does not
support.

## What it checks

In order (the prompt's checklist): every Done when box has evidence in the diff; tests exist,
pass and would fail without the change; correctness; scope (nothing outside Requirements and
Touches, nothing from Not in scope); leaks of private names or values; duplication of existing
code; the repository's rules, including changes under `.github/` by a worker; and, in a public
repository, the public-writing rules.

## Skipped tests

A reviewer is given no test database or other service your CI may provide, so tests that need one
are skipped in the review even though the test command succeeds. The reviewer names them, and the
posted review lists them under "Skipped in this review (not passed)", followed by each CI check run
on the reviewed commit with its conclusion, as read when the review was queued (green checks include
skipped and neutral runs). CI is called successful only when at least one run concluded success and
none failed. The list is the reviewer's report, and nothing checks which run, if any,
ran those tests: see its log if it matters.

## Blocking findings and notes

| | Blocking | Note |
|---|---|---|
| Blocks the merge | Yes | Never |
| Needs proof | Yes: a reproducer it ran, or the exact SPEC line, or the exact RULE line, quoted | No |
| Numbered | F1, F2, … per pull request | Also numbered, listed under "Notes (never blocking)" |

The coordinator checks every review before it accepts it, and refuses (the reviewer must
correct it):

- a blocking finding without proof;
- a SPEC quote that is not in the SPEC the reviewer was given;
- a reproducer that is not a test command: `go test`, `go vet`, `cargo test`, `cargo clippy`,
  `just test`, `uv run pytest` or `npm test`, with no shell, no path outside the repository and
  no option that runs a program of its own (anything else, a `git` command included, is a quote);
- a note whose proof is a SPEC or RULE line (a finding that the code breaks such a line is
  blocking, so it cannot be downgraded);
- verdict `clean` with a blocking finding open, or `changes` with notes only;
- verdict `clean` on a pull request that changes code (anything but `.md`, `.markdown`, `.rst`
  and license files) when `checked` does not show a test command and its result, or `skipped` is
  not given (`[]` when no test was skipped);
- in round 2 and later, a new blocking finding on a file that did not change since the last
  reviewed head, unless it has a reproducer; and any finding already settled.

## The rules you configure

| Option | What it adds |
|---|---|
| `coordinator.dispatcher.rules.review` | Files (a list) a reviewer's and an arbiter's prompt names as RULES besides `AGENTS.md`. |
| `coordinator.dispatcher.rules.public` | The file of rules for writing in a public repository, added to the RULES there. |
| runner: `claude.review_dirs` | Folders a Claude reviewer may read besides its worktree: put the folder holding the rules files here. |

The files are not read or checked at start: their paths go into the prompts, and the reviewer
reads them when a review runs, so a wrong path shows only then. Check the paths, and that a Claude reviewer may read their folder.

A finding that quotes one of these files' lines is a blocking finding with a RULE proof.

## What a reviewer session is given

A reviewer's `TMPDIR`, `GOCACHE` and `CARGO_TARGET_DIR` (and a Claude reviewer's
`CLAUDE_CODE_TMPDIR`) point into a private `.coordinator-review-*` folder in its worktree, which
is removed with the worktree (also what a test left read-only there). The same holds for
arbitration and verification sessions, and their prompts tell them to keep to it. A reviewer builds and tests with those variables as given and does
not set its own target, cache or temporary folder elsewhere (for example under `/tmp`): output
there outlives the review and can fill the system's temporary folder when reviews run in parallel.

A reviewer is given no way to write to GitHub, but it is not contained: it runs as the runner's
user, so a reviewer (or the tests it runs) that went looking could find whatever credentials that
user can read. What it is given:

- its environment has no GitHub token, no git credentials and no SSH agent, so it cannot push,
  comment or open anything;
- its only connection to the coordinator is the MCP server `review`, whose one tool is
  `submit_review` (`submit_arbitration` for an arbiter, `submit_verification` for a verifier), with a token valid only while that review
  runs;
- a Claude reviewer has only the Read, Grep, Glob and Bash tools and none of the user's or the pull
  request's settings; every MCP server but `review` is turned off for a Codex reviewer;
- the worktree is removed when the session is gone.

It is not sandboxed: a Claude reviewer runs with its permission prompts skipped and a Codex
reviewer with full access, and it runs the pull request's tests as the runner's user, the same
trust as the worker that wrote them; what that user can read or change, it can. Reproducers in disputes run in a sandbox (`bwrap`: no network, the
worktree the only writable place).

## Verifying a finding quoted again

When a round keeps open a finding the worker answered `fixed`, the review is posted headed
**Verifying** and nothing follows yet. One more session of the reviewer's provider checks that
finding alone on the reviewed commit, with the worker's answer and any test it names
([`prompts/verifier.txt`](../../prompts/verifier.txt)), and answers `still_open` (with file and
line) or `fixed`. A comment lists the verdicts, and the loop goes on
([Disagreements and loops](disagreements-and-loops.md#verifying-a-finding-quoted-again)).

## What you see on the pull request

One review (a comment-type review on the reviewed commit), headed
"Independent review, round 2, of <sha>", with one of:

- **Clean**: no open blocking finding. The pull request gets `review:clean`.
- **Changes requested**: the open blocking findings are listed. The issue gets
  `changes-requested`, and the same worker is started again in its worktree to answer each
  finding and push a fix. Its new head, once green, is the next round.
- **Stopped for the owner**: the loop stopped; the pull request gets `review:stuck` and one
  comment for you ([Disagreements and loops](disagreements-and-loops.md)).

Then the notes, a question for the owner if the reviewer found the spec unclear, the skipped
tests, and what it ran ("Checked").

In a private repository the review names the reviewer's provider, model and session, and the
author's provider. In a public repository it names none of them: the header says only
"Read-only, from the issue's spec and the diff only."; who reviewed stays in the coordinator's
records and in `coordinator review-gate`.

If a review's sessions end three times without an answer, it fails and the notice
`review-failed-<owner>-<repo>-<issue>` fires: no review was posted for that head, so the merge
gate stays closed. A new push queues a new review, or use `coordinator review-again` (below).

If each of those sessions was last refused because it gave a clean verdict without showing its
tests run, the loop stops for you instead: `review:stuck`, one comment, and the notice
`review-stuck-<owner>-<repo>-<issue>` with "the reviewer's test output was not accepted".
Comment `/review` to have the same head reviewed again.

## The merge gate

Before you merge, run:

```sh
coordinator review-gate acme/shop 34
```

It is read-only. It prints one line per check and exits with an error unless all hold:

| Check | Holds when |
|---|---|
| `open` | The pull request is open and not merged. |
| `checks green` | Its checks are green on the current head. |
| `independent review` | A posted review of exactly the current head, by the provider that is not the author's, clean, or with every blocking finding settled since. |
| `blocking findings` | No blocking finding is open or waiting for the owner: each is fixed or dropped (by evidence, the arbiter or the owner). An upheld finding stays open until it is fixed. |
| `no changes requested` | `changes-requested` is not on the issue. |
| `no CI files` | Nothing under `.github/` changes. |

`review:clean` is the quick sign on the pull request; the gate is the check. A change under
`.github/` never passes the gate: review and merge it yourself.

## Reviewing again

| You want | Do |
|---|---|
| One more round after the loop stopped | Comment `/review` on the pull request or its issue ([Disagreements and loops](disagreements-and-loops.md)). On a loop with a waiting review, it refreshes that round on the current head instead. |
| The last head reviewed again (new rules, a stronger model, a failed review) | `coordinator review-again acme/shop 34`: the last review is set aside and its round undone; findings it raised are withdrawn (it may raise them again); findings of earlier rounds stay as they are, and one closed as fixed stays fixed. |
| A review from scratch | `coordinator review-again acme/shop 34 all`: every review set aside, every finding withdrawn, the loop starts over. |

`review-again` is refused while a review or arbitration runs, and for a finding that was already
answered or decided (those stand). It takes `review:clean`, `review:stuck` and the review stage's
own `changes-requested` off; the dispatcher then queues the new review.

## Asking for changes yourself

Put `changes-requested` on the issue (not on the pull request; a GitHub "Request changes" review
does not count). Once the worker's session is gone, the same worker is started again with your
comments and reviews in its prompt; the label comes off when that session
ends with a new head pushed. A review finding it left unanswered is for the review of that head.
A decision on the findings does not remove a `changes-requested` you put on, unless its
fix round already ended without success.

When every blocking finding is settled without a push (your `/drop` or `/uphold`, or an arbiter's
decision), the review stage takes its own `changes-requested` off at once, also while a fix or
conflict round is running. That round is left to end and no fix round follows for the settled
findings. `review:clean` is then left to the review of the head after the round
([Disagreements and loops](disagreements-and-loops.md)).

## How answered findings are verified

A finding answered `fixed` stays open until a review of a newer head closes it; it owes the
worker nothing more. Once every open blocking finding is answered (`fixed`, or `disputed` and
settled) and none is owed a change, the next step is that review: when the branch has a head no
review has seen, the review stage takes its own `changes-requested` off and no fix round starts.
This also covers a `/spec` that reopened a finding which a `/drop` then settled, and a fix round
that ended with nothing to push. On a head already reviewed the request stays, as no fix is there
to verify. An `/uphold` of a finding after its `fixed` answer asks for a change again.

A fix round for the review stage's request that ends with no new head leaves the request on. Once
the branch has a head newer than the last reviewed one, the review stage takes the request off and
that head is reviewed. With a `changes-requested` you put on, the newer head is reviewed and your
label stays.

If a review is still held back this way, comment `/review` on the pull request or its issue: it
releases it.

## When a fix round starts

A claim in review with `changes-requested` gets a fix round once its worker's session is gone and
there is a place for one.

- **The review stage's request** gets its round in whatever order its label and the end of an
  earlier fix round are recorded: a review that posts while a round is still under way is answered
  by a further round when that one ends with findings unanswered.
- **A label no round has taken up** is one put on after the last fix round ended. Once a round for
  the request has ended without success, the label that is still on does not start another: remove
  it and add it again.

While such a claim waits for something other than a place, the status page shows
`Changes waiting` (the round did not start, or ended without a new head or with a finding
unanswered) or `Changes held`, with the reason: the worker's last session has not ended, a write of
the label is not delivered yet, the issue is outside the write scope, the provider has no budget
or is paused after a failed start, another claim's Touches overlap, the claim has no branch, or no
dispatcher worker holds the claim. `Changes held` also shows on a round under way whose session
[ended its turn](handoffs-conflicts-checks.md#a-session-that-stays-after-its-turn) without finishing
it. In `/api/status` these are the claim's `waiting` and `held`.
