# Budget and sessions

How coordinator-core keeps worker sessions within your Claude and Codex plans, how many run at
once, and how it stops one session from using too much. The rules themselves are in
[DESIGN §8](../DESIGN.md#8-budget-readings-gate-logins-sessions) and
[§9](../DESIGN.md#9-the-dispatcher). This guide covers what you set, what you must provide, and
what you will see.

Four limits act on every new session, in this order:

1. **Budget:** may this provider take work at all, and which work (`coordinator.budget`)?
2. **Places:** is there room in this repository for this provider, and on the machine
   (`workers`, `max_sessions`)?
3. **Touches:** does this issue overlap work running or waiting in review in the repository?
4. **Ceiling:** once a session runs, how many tokens may it spend on the issue
   (`coordinator.ceiling`)?

## Usage windows and limits

Each provider's plan has usage windows: `5h` (300 minutes) and `weekly` (10080 minutes). For
each provider you name the windows that must be known, and two limits in percent of a window:

```json
"budget": {
  "stale_after": "20m",
  "providers": {
    "claude": {"windows": ["5h", "weekly"], "routine": 75, "urgent": 95},
    "codex":  {"windows": ["weekly"], "routine": 65, "urgent": 95, "warn_unknown_after": "2h"}
  }
}
```

- `routine`: at or above this share of any known window, the provider takes only urgent work.
- `urgent`: at or above this share, it takes nothing. It must be at least `routine`.
- `windows`: the windows that must have a reading. List only what the plan reports. Some Codex
  plans report only a weekly window.
- `stale_after`: a reading older than this counts as unknown.
- `orchestration.warn` and `orchestration.stop` are reserved. They are checked, but nothing uses
  them yet.

**Urgent work** is an issue with the label `urgent`. A maintainer adds it by hand or with the
`/urgent` command on the issue. All other work is routine. When urgent work cannot start for want
of a place or because of Touches, the dispatcher pauses the routine session of the same worker
agent that is in its way, or, with every place taken, the one started last. The urgent issue never
waits for the paused claim's Touches. Where it needs the paused session's place or budget, it
starts once the runner has reported that session gone; until then the status page says the session
paused for urgent work has not ended. Once the urgent issue is claimed it no longer counts as
waiting: the paused claim is resumed as soon as it has a place and its Touches are clear, while
the urgent work may still be running.

Leave `coordinator.budget` out and nothing is held back. `budget`, `ceiling` and `auth` all need
`usage.dir`.

### Unknown usage: one session at a time

The gate never treats a missing figure as spare:

| The provider's windows | New claims |
|---|---|
| all known, all under `routine` | any work |
| a known window at or above `routine` | urgent work only |
| a known window at or above `urgent` | none, whatever the other windows say |
| under `routine`, but a window unknown (missing, older than `stale_after`, or reset since) | **one session of the provider at a time**: refused while any of its agents holds a working claim or a claim in review with a fix under way (reviewer sessions do not count) |
| over `routine` with another window unknown | urgent work, one session at a time |

A provider's login that the login checks judge failed also gets no new claims
([Logins and credentials](logins-and-credentials.md#login-checks)). The gate never stops a
running session: it finishes. An agent of the provider `other` is not gated.

The refusal says why, for example
`budget: codex at 72% of its weekly window (routine limit 65%); only urgent work`.

### Budget notices

Notices need a `notifier.alertmanager` section; without one nothing is sent, and nothing warns
about it. On the route `notifier.alertmanager.routes.budget`, checked every minute:

| Notice | Severity | Fires |
|---|---|---|
| `budget-<provider>` | warning at `routine`, critical at `urgent` | a known window at the limit; ended when it is under again |
| `budget-unknown-<provider>` | warning | with `warn_unknown_after` set: no reading of any window for that long |

Set `warn_unknown_after` for a provider whose readings come from a timer (Codex). Leave it out
for Claude: Claude's figures arrive only while a session runs, so a quiet night is not a fault.

## The usage-readings files (your deployment provides them)

The coordinator does not ask Claude or Codex for usage. The logins belong to the runner's user,
and the service runs as its own user with the home folders hidden. Something on the runner's
machine, running as the runner's user, must write these files into `usage.dir`. The service
reads that folder every `usage.poll` (default `1m`) and only reads it, once it leads and its
GitHub mirror is built: with a GitHub token that does not work, the readings are never taken and
the status page shows every window as unknown. Get GitHub working first (the README's Quick
start says how to tell).

| File | Written by (for example) | Used by |
|---|---|---|
| `claude.json` | a Claude Code status line script, on each redraw that shows rate limits | the budget |
| `codex.json` | a timer that asks the Codex app server (`account/rateLimits/read`) | the budget |
| `auth/<provider>.json` | a timer that checks the logins | the login checks ([guide](logins-and-credentials.md#login-checks)) |
| `sessions/<tool>-<session id>.json` | a timer (for example every 2 minutes) that counts tokens in the sessions' transcripts | the token ceiling |

Write each file whole and then rename it into place, so the service never reads half a file. The
folder must be readable by the service's user. With `examples/systemd/coordinator.service`, use a
folder outside `/home`, such as `/var/lib/coordinator/usage`.

### `claude.json` and `codex.json` (version 1)

The timestamps below are examples; a file in use carries current ones (`date +%s`), or it reads
as stale or reset:

```json
{
  "schema_version": 1,
  "tool": "codex",
  "updated_at": 1767225600,
  "windows": {
    "weekly": {"used_percent": 40, "resets_at": 1767484800, "window_minutes": 10080}
  },
  "unavailable_windows": {"5h": "not reported by this plan"}
}
```

- `tool` is the file's provider. `updated_at` is when the figures were measured, in Unix seconds.
  For a status line, use the redraw's time. A window can give its own `measured_at_us` in Unix
  microseconds, in or before that second. This preserves the age of a window the redraw
  did not confirm and distinguishes two changes in the same second. Without it the reader
  uses `updated_at`.
- Each window's key is its name, `5h` or `weekly`, and `window_minutes` must be its length: 300
  or 10080.
- `used_percent` is 0 to 100. `resets_at` (Unix seconds) is optional.
- `unavailable_windows` lists windows the tool did not report, with a reason.

A window is left out (unknown) when:

- the file is missing;
- its `tool` is wrong, its `schema_version` is not 1, or it has no `updated_at`;
- `updated_at` is more than 5 minutes in the future;
- the percentage is missing or outside 0 to 100;
- the key and the length disagree, or the length is neither 300 nor 10080;
- the window is also listed as unavailable;
- its `resets_at` has passed.

A file without `schema_version` is read under the older rules in DESIGN §8.

### Reference status line writer

Build [usagewriter](../../cmd/usagewriter) with `go build -o bin/usagewriter ./cmd/usagewriter`.
Run it as the runner's user on every [Claude Code status line](https://code.claude.com/docs/en/statusline)
redraw. For example, with the binary installed in `/usr/local/bin`, use this setting for a
status line that only records usage:

```json
{"statusLine":{"type":"command","command":"/usr/local/bin/usagewriter -dir /var/lib/coordinator/usage"}}
```

If you already display a status line, pass the same JSON on standard input to the writer
and to your display command. The writer prints nothing. Use one writer for all sessions on
the same plan. The directory must exist and support file locking. Give it a shared group
and the setgid bit so the service can read `claude.json` (mode `0640`).

The input has a `session_id` and, after a response, `rate_limits.five_hour` and/or
`rate_limits.seven_day`. The writer compares each window's `used_percentage` and `resets_at`
with that **session's** previous pair in `.claude-seen.json` (mode `0600`). The first pair
or a change to either value wins for that window, in the order writers take the directory
lock. A repeat refreshes the measurement time only if both values still match the published
window. This keeps a slowly changing weekly percentage fresh. The status line supplies no
measurement time, so even an idle redraw can keep a matching figure fresh. A missing or
expired window confirms nothing.

For example, one session reports 40% and another then reports 90%. Redrawing 40% leaves
90% and its measurement time alone. If the second session now reports 5% with the same
reset time, the budget sees 5% on the next poll. Redrawing 5% refreshes that reading.
A new reset time starts a new window even at the same percentage.

### Clear a provider's reading

Remove its file as the writer's user, for example:

```sh
unlink /var/lib/coordinator/usage/claude.json
```

Use `codex.json` for the other provider. Leave `.claude-seen.json` in place so idle redraws
stay ignored. On the next poll that sees the file missing, all its windows count as unknown
until each gets a newer measurement. The normal one-session limit applies. The coordinator
keeps the cleared history for the usual 30 days. An unreadable or malformed file does not
clear stored readings.

To ensure the poll sees the file missing, pause the writer until the next successful poll.
If the writer publishes a partial report first, the coordinator keeps the previous readings
for omitted windows until they go stale or reset.

If the writer rejects the history after a clock change, check the clock and wait until it
catches up with the last measurement. If the history is corrupt, stop the writers and move
`.claude-seen.json` aside. Resume with fresh responses in all sessions, since the first redraw
from each session will count as a new figure.

### `sessions/<tool>-<session id>.json` (version 1)

```json
{
  "schema_version": 1,
  "tool": "claude",
  "session_id": "0f6c2a1e-0000-4000-8000-000000000001",
  "cwd": "/srv/worktrees/shop-12",
  "updated_at": 1767225600,
  "tokens": {"input": 120000, "output": 40000, "cache_write": 300000, "cache_read": 9000000},
  "worktrees": {
    "shop-12": {"input": 120000, "output": 40000, "cache_write": 300000, "cache_read": 9000000,
                "first_at": 1767220000}
  }
}
```

- `tokens` is what the session spent over its whole life.
- `worktrees` is what it spent in each worktree, keyed `<repo name>-<issue>` (the folder the
  runner makes), with `first_at` the first time it worked there.
- Count a step's tokens in the worktree the session works in at that time.
- Counts only grow, and none may be negative. Hold only numbers: no prompts and no text.

## Token ceilings and the wrap-up

A runaway session must not use up the routine share. With `coordinator.ceiling`, each claim has a
ceiling in **weighted tokens**, by the issue's Size:

```json
"ceiling": {"tokens": {"S": 4000000, "M": 8000000, "L": 16000000},
            "default": 8000000, "grace": "15m", "hard": 1.5}
```

Weighted tokens are input + output + cache writes + a tenth of cache reads. A claim is charged
what its provider's sessions spent in its worktree since the claim began. Work done before the
claim, or for an earlier claim of the same issue, is not charged. The total is shown on the status
page.

Every minute the leader looks at each working claim:

1. **At the ceiling** (`tokens` for the issue's Size, `default` without one), the claim is told
   to wrap up, once. The issue gets a comment, and every `heartbeat` answers `wrap_up`: push what
   you have and open the pull request, or release.
2. **After `grace`**, or at once at `hard` × the ceiling, the claim is stopped. If GitHub shows
   an open pull request from the claim's branch that closes the issue, the claim is left to the
   pull request instead. Otherwise the claim is closed with a comment naming the branch, the issue
   goes back to Todo, and the session is ended.

Claims in review are not counted. A fix round has a ceiling of its own, counted from when it
began. Review sessions stop at the size S ceiling, whatever the issue's size. The example numbers
are starting points: tune them from what your sessions actually use.

## Places: `workers` and `reviewers` per repository, `max_sessions` per machine

Three caps decide how many dispatcher sessions run at once. Every session holds its place until
the runner reports its process gone. Worker sessions and fix rounds hold a worker place; reviews
and arbitrations hold a reviewer place, so a repository set to 0 workers to hold new work still
has its open pull requests reviewed.

| Cap | Where | Default | Range |
|---|---|---|---|
| Workers, per repository and provider | `workers` in the repositories file (`tracker.github.workers` without one) | 2 per provider for a written repository that names none, or names only the other provider | 0 to 8 |
| Reviewers, per repository and provider | `reviewers` in the repositories file (`tracker.github.reviewers` without one) | 1 per provider, likewise | 0 to 8 (0 stops that provider's reviews there) |
| On the machine, in all | `coordinator.dispatcher.max_sessions` | 6 (also when set to 0) | 0 to 16 |

```json
"repositories": {"shop": {"full_name": "acme/shop", "project": "Shop",
                          "workers": {"claude": 0, "codex": 0}, "reviewers": {"claude": 1, "codex": 1}}}
```

`max_sessions` is the machine's capacity for builds side by side, not a budget. The budget
decides above all three caps: over its routine limit a provider starts only urgent work, over its
urgent limit nothing, and with its usage unknown one working session at a time in all
repositories together (as the table above counts them). A worker session not yet given
work holds a worker place in every repository.

## Touches: keeping overlapping work apart

The issue form's **Touches** section (`submit_task`'s `touches`) lists the paths or folders a
change will touch, one per line or separated by commas:

```markdown
### Touches

internal/billing
web/src/cart.tsx
```

A new session passes over an issue whose Touches overlap those of an open claim in the same
repository. A claim counts while it is working, in a fix round, paused for urgent work until its
session is gone (never against the urgent issue it was paused for), or waiting in review: its files stay held until its pull request is merged or
closed, or the claim is released. A claim whose review loop stopped for you still counts; release
it to let the others start. The status page names the claims and pull requests an issue waits for.

Paused work resumes under the same rule. A fix round waits only for claims at work, so two pull
requests already in review never wait for each other.

Two paths overlap when one is the other or lies under it, by whole path segments: `internal/billing` overlaps `internal/billing/tax.go`, but not
`internal/billingx`.

An issue with no Touches (empty, `none`, `n/a`, or `all`) stands for the whole repository. It
waits until no claim is open there, and nothing starts beside it, except urgent work that paused
it. `submit_task` accepts such a task and says so in the `warning` of its result.

Known limits:

- An issue with no Touches can keep waiting while narrower issues keep the repository busy.
- Sessions you start by hand are not limited.
- A conflicting pull request, sent back to its worker to merge the base, remains the fallback.

## What the status page shows

The page is served at `server.status_listen` and refreshes every 10 seconds:

- **A card per provider:** each window's used share, when it resets and when it was measured. A
  window the budget requires is marked "gates work". The card's chip shows the gate's own
  judgement: Taking work, Urgent only, No work, or No budget set. Below that, the reason, and the
  login's state.
- **What needs a look**, at the top: "<provider>: routine work held", "<provider>: no work at all",
  and failed or expiring logins.
- **Open claims:** each claim's state, lease and session, and its **Tokens** used so far (compare with your `coordinator.ceiling` for its size).
- **Dispatcher sessions:** open sessions and those ended in the last 24 hours, with model, state,
  activity, and when each was last seen, gone and ended.
- **Dispatcher:** whether the configuration allows it, the owner's switch, and who switched it
  and why ([Operations](operations.md#turn-off)).

"No reading yet: every window is unknown" under a provider means no usable file has arrived.
Check the writer and the rules above.
