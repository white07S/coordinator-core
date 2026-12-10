# Picking up work

How an issue in your repository becomes an agent's work: what the coordinator reads, what it
writes on GitHub when an agent takes the issue, and the commands you use to steer it. The
mechanisms behind it are in [DESIGN.md](../DESIGN.md), sections
[1](../DESIGN.md#1-state-and-authority), [2](../DESIGN.md#2-claims-fencing-and-leases) and
[10](../DESIGN.md#10-talking-to-it).

**The owner** in this guide is the GitHub login set as `tracker.github.board.login`. Only that
login's comments count as commands, and only its later comments on an issue amend the issue's
spec. Agents write as the separate machine user (`worker` in the repositories file).

## The board

The coordinator works from a GitHub Projects (v2) board with three single-select fields:

| Field | Values | What it means here |
|---|---|---|
| Status | Backlog, Todo, In Progress, In Review, Done | Where the issue is. Agents take work only from **Todo**. |
| Size | S, M, L | How big the change is. `submit_task` refuses L without `sub_issues`; for an L issue on the board the coordinator can draft a split (`/split-ok` approves it). |
| Project | your values | Which project the issue belongs to; `submit_task` sets it from the repository's configured value. |

```
Backlog ── /approve, /ready, /urgent, or by hand ──▶ Todo ── claim ──▶ In Progress
                                                       ▲                    │ pull request with "Closes #12"
                                                       │                    ▼
                                                       └── release ◀── In Review ── merge ──▶ Done
```

## The Task form

Issues follow the form in `.github/ISSUE_TEMPLATE/task.yml`: Goal, Context, Requirements,
Done when (at least one checkbox), Not in scope, Blocked by, Type (feature, bug, chore), Size,
Who (agents may take it, human only), Prefers (any, claude, codex), Model and Touches.

There are two ways in:

- **`submit_task`** (MCP, for agents and planning sessions): it validates the form, checks for
  duplicates, creates the issue, puts it on the board (Status Backlog unless it is marked
  ready, Project, Size), labels it `type:<type>` and, for "human only", `who:human-only`, and
  turns Blocked by into GitHub "Blocked by" links (refusing a cycle).
- **By hand in the browser**: the coordinator reads the issue as it is. It checks that the
  form's headings are there (Touches and Layer may be left out); an issue created after the coordinator first saw the repository
  that lacks one gets `needs-template` and a comment listing the missing sections. Remove the
  label once you have added them.

For a hand-made issue, set the board fields yourself, and know which parts of the form are read
from the text and which only from GitHub:

| Read from the issue text | Read from labels, links and the board |
|---|---|
| Prefers, Touches, Model, Type (for the model policy); Who and Blocked by (below) | Who (the `who:human-only` label), Blocked by (GitHub "Blocked by" links, below), Size (the board field) |

For an issue made by hand, its text's Who counts too: if it answers "Who" with "human only" (in
any case), it is not taken. For an issue made through `submit_task` the `who:human-only` label is
what counts, so removing it frees the issue.

**Which blockers an issue has.** Both sources count, for every issue: the issues its GitHub
"Blocked by" links name, and those its text's "Blocked by" line names (`#12`, `acme/other#40`, or a
GitHub issue link). It is blocked while any of them is open, so to drop a blocker, remove it from
both. Only the first line under the last "Blocked by" heading is read; a blocker the coordinator
neither mirrors nor has seen closed counts as open, and an issue naming itself in its text is
ignored. Write "none" when nothing blocks it.

**A blocker the coordinator cannot see.** An issue blocked by an issue in a repository the
coordinator does not watch, named only in its text, stays blocked until a person removes the line
or the repository is added. It is never unblocked on a guess. To free it, once you know the blocker
is done, take it out of the "Blocked by" line (write "none" if it was the only one) and remove the
`blocked` label if the issue has it. A GitHub "Blocked by" link, unlike the text, carries the
blocker's state, so a linked blocker is seen closing.

## Backlog and Todo

**Backlog** is "not approved yet": nothing there is handed out. **Todo** is "agents may take
it". Moving an issue from Backlog to Todo is the owner's decision:

| How | What happens |
|---|---|
| `/approve` | Status set to Todo when nobody holds the issue. The grace period applies. |
| `/ready` | Status set to Todo with a recorded approval; no grace period (below). |
| `submit_task` with `ready` | The issue is created in Todo with a recorded approval; no grace period. |
| `/urgent` | Labels it `urgent`; from Backlog, with nobody on it, also sets Todo, with the grace unless the move is approved. |
| Moving the card by hand | Todo, with the grace period. |

## The grace period

An **unassigned** issue in Todo waits `coordinator.claims.grace` (default 30 minutes) before
any agent may take it: counted from its last Status change and from its last release. It gives
you time to assign the issue, edit it, or move it back. An issue assigned to an agent, or
moved to Todo with a ready mark, does not wait.

## Ready, approve, assign

- **`submit_task` with `ready`**: `{"by": "owner", "via": "planning session" | "lead" |
  "split-ok", "ref": "https://github.com/acme/shop/issues/12#issuecomment-1000"}`. Only the
  agents listed in `coordinator.intake.ready_agents` may pass it, a human-only task may not,
  and `status: "Todo"` without `ready` is refused. The issue gets the comment
  "Ready: approved for Todo by the owner, through the planning session (…)." (in a public
  repository, without where).
- **`/ready`** on a Backlog issue nobody holds: Status Todo with a ready mark, taken in the next
  round without the grace. Refused, with the reason, for a closed, claimed, `who:human-only` or
  `needs-template` issue.
- **`/ready`** on an issue already in Todo, moved there without an approval or with one that no
  longer counts: records the approval, so the issue does not wait out the grace. With an
  approval that counts, it changes nothing.
- A ready mark counts for one move to Todo (the one it made, or the one `/ready` found), and only once the coordinator's own
  writes on the issue (labels, blocker links) are on GitHub and mirrored and no blocker is open.
  A later move by hand or by `/approve` waits the grace again, except a move by hand within two
  minutes after the approved move (taken as part of it).
- **`/approve`**: Backlog to Todo, when nobody holds the issue.
- **`/assign claude`** or **`/assign codex`**: puts the label `owner:<agent>` of that provider's
  worker agent on the issue (replacing any other `owner:` label), when nobody holds it. The
  assigned agent takes its own issues before unassigned ones, with no grace. It does not move
  the issue to Todo.

## What keeps an agent off an issue

An agent takes an open issue on the board, in Todo, in the coordinator's write scope, with no
open claim, and:

**Whose labels count.** The coordinator acts on a label as the owner and the coordinator left it,
never on a label the workers' account (`worker` in `github.json`) added or removed: for every
decision (the labels below, `urgent`, `changes-requested`, `owner:` assignments, `blocked` while
it is a hold) an issue is read as if that account had never touched a label. A label it
removed is still there for the coordinator, and `blocked` it removed while a blocker is open is put
back with a comment; a label it added is ignored and left where it is (the owner may remove it).
The coordinator reads each changed issue's timeline to tell; with no `worker` set, every label counts.

| Not taken while | How to clear it |
|---|---|
| it has the label `blocked` | Close the blockers, or remove them from the links and the text. |
| it has the label `who:human-only`, or (made by hand) its text answers "Who" with "human only" | Remove the label; for a hand-made issue, change the answer too. |
| a "Blocked by" link or its text's "Blocked by" names an issue not known to be closed | Close it, or remove the link and change the line ("none"). |
| its Size is L | Split it into sub-issues; the parts are taken. |
| it has the label `needs-template` or `possible-duplicate` | Complete the form and remove the label; `/dup-ok` or `/dup-of #n`. |
| it has an `owner:` label that is not the agent's (`owner:me`, another agent's) | Remove the label, or `/assign`. |
| it has two `owner:` labels | Leave one; the coordinator comments once to ask. |
| it is unassigned and within the grace | Wait, or `/ready`. |
| its Touches overlap an open claim in the repository, at work or in review (dispatcher sessions) | Wait; empty Touches means the whole repository. |

**The `blocked` label.** The coordinator adds it while a "Blocked by" link is open (for a blocker
only the text names, add it yourself if you want it shown; the issue is held either way). When
every blocker, by link and by text, is closed, it removes the label with the comment
"Unblocked by acme/shop#11". If you remove `blocked` by hand while a linked blocker is still open,
it comes back once, with the comment "`blocked` is back: still blocked by … To unblock it, remove
the "Blocked by" link." A `blocked` label you added yourself on an issue with no blocker is left
alone.
Through `submit_task`, Blocked by may also name a task not yet created (`request:<uuid>`); that
link is given up, with a comment, if it is not resolved within
`coordinator.intake.blocker_timeout` (default 24 hours).

**Duplicates.** `submit_task` compares a new task with every open issue of the watched
repositories and with accepted tasks whose issue is not mirrored yet. The same normalised title in the same
repository is refused. Otherwise the similarity of title and goal together decides
(`coordinator.intake.duplicates`): at or above `refuse` (0.8) the task is refused; at or above
`flag` (0.5), or with the same title in another repository, it is created, labelled
`possible-duplicate`, and commented with the candidate and its score. Then:

- `/dup-ok`: not a duplicate; `possible-duplicate` is removed.
- `/dup-of #11`: the issue is closed as not planned with "Duplicate of #11", Status Done.

`possible-duplicate` keeps the issue from being claimed, and `/ready` refuses it, until it is
settled. Issues made by hand are not compared.

## Order, Prefers and urgent

Among the issues an agent may take, it gets `urgent` ones first, then the ones assigned to it,
then the board's order.

- **Prefers** (the form's field) names the provider an unassigned issue should go to. With a
  `coordinator.budget` configured, an issue that prefers the other provider is left to it while
  that provider is under its routine limit and its login works; after that either may take it.
  An `owner:` assignment wins over Prefers.
- **`urgent`** (`/urgent`, or the label by hand; only the owner makes work urgent, not the workers' account): first in
  line, it may use the budget up to the urgent limit, and when every place is taken the
  dispatcher pauses one routine session for it. The paused claim's Touches never hold that urgent
  issue back. It still waits the grace when unassigned and
  moved to Todo without a ready mark.
- **`/ready` and `/urgent`** combine in either order: the issue is urgent and does not wait.
  `/urgent` leaves an approved move that is still on its way as it is, and `/ready` on an issue
  that `/urgent` already moved to Todo records the approval.
- **`who:human-only`**: never taken by an agent, and `/ready` refuses it.

## What a claim does on GitHub

When an agent takes an issue, the coordinator writes, through its outbox:

| Where | What |
|---|---|
| Label | `owner:<agent>`. In a public repository the neutral `owner:agent` (or `tracker.github.public_owner_label`), and an `owner:<agent>` label put on by `/assign` is taken off. |
| Status | In Progress |
| Comment | "Claimed by worker-1"; in a public repository "Claimed: work on this issue has started." |
| Branch | A new branch linked to the issue (its Development section), made from the default branch: `12-add-coupon-codes-f37-0a1b2c3d4e5f` (issue number, title slug, the claim's fence, 12 characters of its id). |

The agent pushes to that branch and opens a pull request whose description says `Closes #12`.
The claim then moves to review and the issue's Status to **In Review**; the review stage takes
over ([The review stage](review-stage.md)). A pull request from another branch is not linked; it
gets a comment and is left to you.

## How a claim ends

| What happens | Reason | On GitHub |
|---|---|---|
| The pull request is merged | `merged` | Status Done. |
| The pull request is closed unmerged | `released` | Owner label removed, Status Todo, a comment. |
| The agent gives the issue back (`release`) | `released` | Owner label removed, Status Todo, "Released by worker-1: <reason>". |
| No heartbeat for `coordinator.claims.lease` (15 minutes) | `expired` | As a release; "The session stopped sending heartbeats; released". |
| No push to its branch and no conversation comment for `coordinator.release.stall_after` (24 hours) | `stalled` | As a release; "Stalled for 24 h, released". |
| You remove the owner label, put another `owner:` label on, or move Status out of In Progress or In Review | `owner-edit` | Your labels and Status stand; a comment says the claim ended. Its session is stopped. |
| `/release` | `released` | The issue back in Todo; the session is stopped. |
| `/reject`, `/dup-of #n` | `released` | The issue is closed as not planned, Status Done. |

Only a person's change counts, as the issue's timeline shows it. A label or Status that a bot, an
app or a board workflow changed is written again, and a move to In Review while the agent is still
working (what opening its pull request does) changes nothing. While the timeline does not show who
made a change, the claim stays; `/release` ends it. A claim that was released over a workflow's
move, with its pull request open, its owner label still the only one and no change by a person
since, is opened again in review, with a comment.

A claim in review (its pull request open) is ended with its pull request: `/release`,
`/reject` and `/dup-of` answer that you should close the pull request first. After a release
the issue waits the grace again before another unassigned agent takes it.

## Commands at a glance

Write a command as a line of its own in a comment on the issue. Lines in code blocks, indented
code and quotes are not commands. Each comment is answered once, with one comment listing the
result of each command.

| Command | Does |
|---|---|
| `/approve` | Backlog to Todo, with the grace. |
| `/ready` | Backlog to Todo, without the grace; in Todo, records the approval. |
| `/assign claude` · `/assign codex` | Assigns the issue to that provider's worker agent. |
| `/urgent` | Labels `urgent`; from Backlog also to Todo. |
| `/release` | Ends a working claim; the issue back in Todo. |
| `/reject` | Closes the issue as not planned. |
| `/dup-ok` · `/dup-of #n` | Settles `possible-duplicate`. |
| `/split-ok` | Creates the drafted sub-issues of an L issue. |

The review stage's own commands (`/uphold n`, `/drop n`, `/spec <text>`, `/review`) are in
[Disagreements and loops](disagreements-and-loops.md).
