# Disagreements and loops

What happens after a review asks for changes: how the worker answers, how a disagreement
between the worker and the reviewer is settled, how the coordinator stops a review loop that is
going nowhere, and what you do then. It follows [The review stage](review-stage.md); the
mechanism is in [DESIGN.md, section 9](../DESIGN.md#9-the-dispatcher) ("Disputes (case 1)" and
"Loops (case 2)").

Commands here are the owner's (the login in `tracker.github.board.login`), written as a line of
their own in a comment on the pull request or on its issue. On a pull request only these four are
commands: `/uphold n`, `/drop n`, `/spec <text>` and `/review`.

## How the worker answers

After a review with changes, the same worker is started again in its worktree. It answers every
open blocking finding with the MCP tool `answer_findings`, once per round (a later answer
replaces the earlier one). While fixing, it calls `heartbeat` every five minutes and immediately
before answering findings or pushing. The response's `spec_amendments` contains the current
amendments, each with `text` and its source `url`; apply them before continuing. A fix heartbeat
does not renew a working lease (`lease_seconds` is zero).

The answer choices:

| Answer | Must give |
|---|---|
| `fixed` | The commit that fixes it. |
| `disputed` | The reason, and the evidence: a test, a command and its output, or the SPEC or RULE line that says otherwise. |

Only the claim's current holder may answer, only open blocking findings, and a finding that has
been decided cannot be disputed again: the worker must fix it. Notes are never answered; they
never block.

"Fixed" is a claim, not a decision: the next round's reviewer looks at the new head and either
closes the finding (it does not list it again) or keeps it open, and then the finding is
[verified](#verifying-a-finding-quoted-again). A `fixed` answer may also give a reason and the
test that shows the fix; the verifier gets them.

## Verifying a finding quoted again

A reviewer that does not find the change that answers a finding quotes it again, so a quote alone
does not count as a repeat. One fresh session of the reviewer's provider checks that one finding
on the reviewed commit, with the answer:

| Verdict | Effect |
|---|---|
| `fixed` | The finding is closed. With nothing else open, the pull request gets `review:clean`; otherwise the loop goes on. |
| `still_open`, with file and line | A confirmed repeat: the loop stops (`repetition`). |
| none (its sessions ended or reached the token ceiling) | The loop stops for you. |

Until every verification of a round has answered, no round is queued, no changes are requested
and no stop is declared. Your `/uphold` or `/drop` meanwhile wins over a verdict.

## How a dispute is settled

Each disputed finding is settled once, before the next round, and the decision is final for the
pull request. While a dispute is pending, no new round is queued.

```
disputed ──▶ has a reproducer? ── yes ──▶ run it in a sandbox on the head ──▶ a test fails:  upheld
                 │                                    │                      tests pass:     dropped
                 no                                   └── anything else ──┐
                 ▼                                                         ▼
           one arbiter of the reviewer's provider ──▶ upheld · dropped · spec_unclear (to the owner)
```

- **The reviewer's reproducer.** The runner runs the finding's test command on the pull
  request's current head, in a fresh worktree, in a sandbox (no network, no shell). If a test
  fails, the finding is **upheld**; if tests ran and none failed, it is **dropped**. A build
  that breaks, a missing tool or no matching test decides nothing, and the arbiter takes the
  finding.
- **One arbiter.** A finding proved by a SPEC or RULE quote, or whose reproducer decided nothing,
  goes to one fresh session of the reviewer's provider, at most one per finding. Its prompt is
  [`prompts/arbiter.txt`](../../prompts/arbiter.txt); it sees only the SPEC, the diff, the RULES,
  the finding and the dispute, and answers `upheld`, `dropped` or `spec_unclear`.
- **The owner.** When the arbiter answers `spec_unclear`, its sessions end three times without
  an answer, or the worker disputes a finding again after its one arbitration, you get one
  comment on the pull request naming the finding and the commands to decide it.

After a decision, the worker starts again only for blocking findings that still need an answer,
with no pending dispute or question for you and the loop not stopped. Findings answered `fixed`
await review. If every finding is settled, `changes-requested` comes off the issue (only when the
review stage itself had asked for the changes) and `review:clean` goes on the pull request. While
a fix or conflict round is running, the label comes off at once all the same: the round is left to
end, no fix round follows for the settled findings, and `review:clean` is left to the review of
the head. That review can use the current head without a new commit.

## Settled findings are never raised again

A finding that is fixed or dropped, or that a reproducer, the arbiter or the owner has decided, is
**settled**: it is not argued again. From round 2 the reviewer gets them under "SETTLED (never
raise again)", and the coordinator refuses a review that names a fixed or dropped finding by its
number or raises it again with the same file, proof and claim (compared as lower-case words, so
case and punctuation do not matter). An **upheld** finding is the exception: its decision is
settled, but the finding stays open until fixed. It is listed under OPEN too ("upheld: it stands
until fixed"), the reviewer keeps it by its number while it is not fixed (leaving it out means it
is fixed), and the merge gate waits for it. The reviewer's prompt also
forbids asking to undo a change that an upheld finding required.

## The loop and when it stops

A pull request has at most 3 review rounds. Each time a round's review is posted, the
coordinator checks four things; any one of them stops the loop:

| Detector | Trips when |
|---|---|
| `repetition` | A finding the worker answered `fixed` is still open, as [verified](#verifying-a-finding-quoted-again). |
| `oscillation` | A new blocking finding is within 5 lines of one fixed in an earlier round, in the same file: a fix undone, or asked to be undone. |
| `no progress` | A round from the second on closes none of the open findings. |
| Rounds | The 3rd round still has blocking findings open ("the review loop reached its 3 rounds with findings still open"). |

When the loop stops:

- the posted review is headed **Stopped for the owner**, with the reason;
- the pull request gets `review:stuck`;
- the notice `review-stuck-<owner>-<repo>-<issue>` fires (for example
  `review-stuck-acme-shop-12`), naming the pull request, the reason and the open findings, and
  ends when the loop resumes;
- one comment lists each open finding with its proof, the worker's answer and evidence, and any
  decision with its reason;
- no changes are requested and no further rounds run until you act.

## Your commands

| Command | Effect |
|---|---|
| `/uphold 3` | F3 stands until it is fixed. Final for this pull request. |
| `/drop 3` | F3 is dropped and never raised again. Final, also over an earlier `upheld`. |
| `/spec reviewer: <text>` | A note to the reviewer alone (see below). |
| `/spec <text>` | Amends the issue for this pull request: every later SPEC, for the reviewer and the arbiter, carries the text, wherever you wrote it. Findings waiting for you are open again with their dispute ended: the worker fixes them, or disputes them against the amended spec. |
| `/review` | Always answered. On a stopped loop, and on one at its round limit with open findings and no review under way: lifts the stop, removes `review:stuck` and allows one more round. The round reviews the current head, or a newer one if pushed, once its checks are green; it never waits for a new commit. If a fix is owed (an open blocking finding the worker has not answered, or one upheld since its answer), the worker is asked for it first and the round follows the end of that fix round, pushed or not (a fix round that never started [keeps the request](operations.md#prompts-and-failed-starts)). On a loop with a waiting review, refreshes that round on the current head without increasing the round budget. On a loop that used all its rounds on a clean review and did not stop, it depends on the head: a head that only merges the base into the last reviewed one gets a merge-only review; a head with other changes, for example a commit pushed after changes were requested, gets one full round. The command's reply says it is at the limit, and a comment on the pull request then says which was queued, and why. That comment comes from the dispatcher once it has read the head: after a fix round under way has ended, and, with the dispatcher off, when it is on again. |

An amendment that starts with `reviewer:` (`/spec reviewer: build output goes to the review
folder`) is a note to the reviewer alone. The reviewer and the arbiter get it, marked as no
requirement of the work. No worker is given it: not in a prompt, not on a heartbeat, and the
command is cut from the review comments a fix session reads. It reopens no finding. A worker can
still read the conversation on GitHub, so every worker's prompt also says that lines addressed to
the reviewer are not for it. Like any `/spec`, the note ends at a blank line.

An amendment recorded while the fix session runs reaches its next heartbeat. Amendments
recorded before a restart are included in that restart's prompt. Heartbeats repeat all amendments
so a lost response can be retried. The coordinator records the session and first delivery time
for each amendment: a prompt when the runner confirms a successful start, or a heartbeat when
its response is issued. This records delivery, not proof that the text was read. Later reviews
see how many amendments were delivered to the answering session before each answer and always
judge against the current amended SPEC. Sessions started before upgrading need the new heartbeat
instruction to receive live amendments.

`/uphold` and `/drop` take `3` or `F3`, and apply only to blocking findings that are not yet
fixed or dropped. Your decision always wins: a reproducer or arbiter result that arrives later
does not override it.

## What to do

| You see | Do |
|---|---|
| A comment that a finding needs your decision (`spec_unclear`, an arbiter that could not decide, a second dispute) | Read the finding and the worker's evidence. `/uphold n` if the code must change, `/drop n` if not, or `/spec <text>` when the issue was the problem and you want the work to follow the clarified spec. |
| `review:stuck` with `repetition` | The worker says it fixed something the reviewer still sees. Check the finding's proof against the head; `/uphold n` (and `/review`) or `/drop n`. |
| `review:stuck` with `oscillation` | Reviewer and worker are undoing each other. Decide which way the code should go: `/drop n` the finding you disagree with, or `/spec <text>` to say what is wanted; then `/review`. |
| `review:stuck` with `no progress` | The worker could not close any finding. Decide each open one, or `/spec <text>` if the spec asks for something unclear; then `/review`. If the issue is too big, close the pull request and split the issue. |
| `review:stuck` with `the reviewer's test output was not accepted` | No review was posted: no session showed a test command and its outcome line. Check that the tests can run where reviews run, then `/review` to review the same head again. |
| `review:stuck` after 3 rounds | Decide what is left; `/review` grants one more round. |
| `review:stuck` with `the head … has changed since the last review` | The loop had used all its rounds and a commit was pushed after the last one, so it has no review and the gate does not pass. `/review` grants one full round. |
| Every open finding dropped by you | Run `coordinator review-gate`: it can pass on the current head without another round. `/review` reviews that head once more. |
| You want the work done differently altogether | Put `changes-requested` on the issue and say what you want in a comment, or close the pull request (its claim is released and the issue goes back to Todo). |

To have a head reviewed afresh rather than continue the loop (new rules, a stronger model), use
`coordinator review-again <repo> <pull> [all]` ([The review stage](review-stage.md#reviewing-again)).
