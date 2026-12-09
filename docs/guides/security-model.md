# Security model

What keeps the coordinator's sessions apart, what keeps its writes inside the bounds you set,
and, stated plainly, what it does **not** protect against. Read the last section before you
point the coordinator at a repository you care about. The mechanisms, with their tests, are in
[DESIGN.md](../DESIGN.md); this guide links into it.

## Who can do what

| Actor | Writes | Stopped by |
|---|---|---|
| The coordinator | Postgres; GitHub only through its outbox, within the write scope, with the token of `tracker.github.token_env` or `token_file` | the leader lease |
| Worker sessions | their own branch and pull request, with the workers' GitHub token; the coordinator through MCP with their agent's token | the fencing token for MCP calls; for git, only ending the session |
| Reviewer sessions | nothing on GitHub; one MCP tool | the review's own token, valid while the review runs |
| You | anything on GitHub | nothing, by design |

The coordinator's token is normally the owner's own account, so its comments, labels and posted
reviews carry the same author as yours. The coordinator therefore recognises its own comments by
a hidden marker, never by their author ([DESIGN.md, The actors](../DESIGN.md#the-actors-and-what-they-can-do)).

## What isolates sessions

**A worktree per issue.** The runner makes each worker's worktree from the repository's checkout
in the runner's `checkouts`, under `worktrees`, named `<repo name>-<issue>`, on a branch of its
own: `<n>-<slug>-f<fence>-<id12>` (the claim's fence and 12 hex characters of its id). A pull
request is linked to a claim only from that claim's branch in the same repository: a stale
branch, a fork's branch of the same name, or another claim's branch is not linked. A review gets
a new worktree of its own, detached at the reviewed head
(`review-<repo>-<pull>-<sha>-<session>`), never the worker's, removed when the review ends.

**The workers' own GitHub token.** Workers push and open pull requests as a machine user whose
login is the repositories file's `worker`, with the token in the runner's `github_token_file`.
That account has **Write, never admin**: `coordinator go-live check` refuses any other role in the
written repositories, and checks their rulesets (pull requests only, merge commits only, no force
pushes, only Admin bypassing). The token has no `workflow` scope, so a change to
`.github/workflows/` is handed to a maintainer ([guide](handoffs-conflicts-checks.md)). The
runner puts the token in the session's environment as `GH_TOKEN`, makes git use HTTPS through
`gh` for github.com, and refuses SSH, so the checkouts' SSH remotes and keys are not used. The
token is written only to the session's own files (mode 0600) or, for Codex, sent over the
daemon's socket; it is never on a command line. A worker's comment is never a command, because
commands count only from the owner's login.

**Pushes to a public repository.** A worker's push there is checked on the machine first, for
build output, oversized files and private text ([A refused
push](handoffs-conflicts-checks.md#a-refused-push-to-a-public-repository)). It is a guard against
mistakes, not against a session that skips its git hooks.

**Agent tokens over MCP.** Every agent reaches `/mcp` with a bearer token made by `agenttoken`
(printed once; only its SHA-256 hash is stored). The service listens on loopback only
(`server.listen`), and every request is refused unless its Host is a loopback name with the
listen port, its Origin (if any) is its own, and it is not marked cross-site, so a browser page
cannot reach it. Claims are fenced (below), and `/runner/v1/sync` accepts only the runner
agent's token (`coordinator.dispatcher.runner`).

**Reviewers: no GitHub token, one tool.** A reviewer is a fresh session in its own worktree. Its
environment (`runner.ReviewEnv`) has no GitHub token, no git credential helper, no global or
system git configuration, no SSH agent, and points `gh` at a configuration folder that does not
exist, so the owner's login on disk is not read. It reaches one MCP server, `review`, at
`/review`, with a token made for that review alone and valid only while the review runs; that
server offers one tool, `submit_review` to a reviewer, `submit_arbitration` to an arbiter or `submit_verification` to a verifier. No
issue, claim, board or other review is reachable. A Claude reviewer runs with
`--setting-sources ""` (none of the user's settings and none of the pull request's own
`.claude/settings*.json`) and the tools `Read,Grep,Glob,Bash`; a Codex reviewer has every other
MCP server turned off. The prompt never includes the pull request's description, the worker's
transcript or earlier reviews' prose. See [The review stage](review-stage.md).

**Reproducers in bubblewrap.** When a worker disputes a finding that has a reproducer, the
runner runs that test command (only `go test`, `go vet`, `cargo test`, `cargo clippy`,
`just test`, `uv run pytest` or `npm test`, with no option that runs a program of its own and no
path outside the worktree) in `bwrap`: every namespace unshared (no network), the environment
cleared, the machine read-only, the home folder empty but for the toolchains' caches (read-only),
and the worktree the only writable place. Without `bwrap` installed, no reproducer runs; the
finding goes to an arbiter.

**The split drafter.** Split proposals for size L issues are drafted by Claude Code running as a
Unix user of its own (`proposer.user`, through `sudo -n -u`; the runner refuses root or its own
user), with no tools and no MCP servers, in an empty folder.

**The status page** has its own listener (`server.status_listen`), serves only the page and
`GET /api/status`, and answers only loopback names and `server.status_hosts`. It has no login:
put it behind your reverse proxy's.

## The write scope and the outbox

No code writes to GitHub directly. A state change inserts its writes into the `outbox` table in
the same transaction, and one delivery worker on the leader sends them, each once, with a key
derived from its cause ([DESIGN.md §3](../DESIGN.md#3-writes-to-github-the-outbox)).

- **Write scope.** `write_scope` in the repositories file lists the repositories the coordinator
  may write to; a watched repository not listed is only read. An entry's `only_label` limits it
  to issues carrying that label, issues the coordinator created, and their claims' pull
  requests. The outbox checks the scope when it takes a row and again just before each write; a
  row outside is set `held` and never sent. A link between two issues needs both inside.
  `claim_next` hands out nothing outside the scope, and `submit_task` refuses a task for a
  repository outside it. `coordinator would-write [repo]` lists what was held.
- **Changing the scope** is an edit of the repositories file and a restart, never automatic.
  Held writes are not sent afterwards; one-time writes (comments, issues, links) held before are
  listed for you to do by hand if still wanted.
- **Deployment stamp.** Each outbox row carries `coordinator.deployment`, and a delivery worker
  sends only its own deployment's rows: a server pointed at another deployment's database (a
  test suite's) sends nothing. Keep each deployment in its own database.
- **Labels and fields converge.** A label or Status write means "make it equal this value";
  only the newest is sent. When you change a field the coordinator wrote, your edit wins (for
  example, removing the `owner:` label releases the claim)
  ([DESIGN.md §1](../DESIGN.md#1-state-and-authority)).

## Fencing and leases

([DESIGN.md §2](../DESIGN.md#2-claims-fencing-and-leases))

- **One claim per issue.** A unique index allows at most one open claim per issue and one per
  session.
- **Fencing token.** A claim gets its fence when it is made (and a new one when a paused claim
  is taken up again); a fix round's session takes the claim over with the same fence. Every later MCP call of the session
  (heartbeat, release, end, hand-off) presents the claim id and fence; a stale pair is refused
  and changes nothing, including no outbox row.
- **Leases.** A working claim lives `coordinator.claims.lease` (15 minutes) without a heartbeat;
  the dispatcher renews it while it sees the session alive. An expired lease is released by the
  sweep, never revived by a late heartbeat. A claim with no progress (no new branch tip, no
  conversation comment) for `coordinator.release.stall_after` (24 hours) is released even while
  its lease is renewed.
- **Request ids.** `claim_next`, `release`, `end_session`, `handoff_push` and `submit_task`
  take a `request_id` chosen by the caller; a retry with it returns the
  stored result instead of acting twice. `heartbeat` and `answer_findings` are safe to repeat as
  they are, and a review already submitted is refused, not taken twice.
- **The leader lease.** Only the instance holding the leader lease delivers writes, polls and
  runs the dispatcher; each of their transactions checks the lease first.
- **Database time.** Leases and timeouts are compared with the database's `now()`, not a
  process clock.

## Public repositories

A repository in `tracker.github.public` (or with `public: true` in the repositories file) is
treated as one where everything written is public:

- **Identity.** Workers' commits are made as `tracker.github.public_identity` (author and
  committer), whatever the user's git configuration says.
- **No attribution.** Claude Code's attribution (co-author line, generated-with line, session
  link) is turned off in the session's settings. Codex's attribution is a setting of its
  workspace: the prompt tells it to add none, which the program cannot enforce.
- **The prompt.** Workers and reviewers there are told that everything they write is public,
  and are given `coordinator.dispatcher.rules.public`.
- **Neutral labels and comments.** A claim's label is a neutral one (`owner:agent`, or
  `tracker.github.public_owner_label`) instead of `owner:<agent>`. The coordinator's own
  comments and posted reviews name no agent, provider, model or session, and show no error
  detail or configured limit. A maintainer's hand-off pull request has no `Agent:` line.
- **The go-live trial** of the workers' token, which leaves a closed issue and pull request
  behind, runs only in written repositories that are not public, unless named with
  `-trial-in owner/name,...`.
- **Leak checks are yours.** The coordinator does not scan what its workers write. Text the
  agents write themselves (code, commit messages, findings) is theirs; a public repository needs
  its own CI checks for secrets and private names, and they gate the merge like any other check.

## Known limits

These are accepted in this version. Each is a reason to keep the coordinator's machine and
accounts dedicated to it.

- **All sessions run as one OS user.** The runner, its workers and its reviewers run as the
  user whose Claude Code and Codex logins they use. The worker's environment (its token, HTTPS
  only, SSH refused) is a convention, not a boundary: workers run with permissions skipped, so a
  worker led there by an issue's text could undo the environment and use that user's SSH key,
  `gh` login or the runner's own tokens, or post a command as the owner. A real boundary is a
  Unix user of the workers' own with only the worker token, its own checkouts and logins; that
  is a change of the deployment, not of the program
  ([DESIGN.md §9](../DESIGN.md#9-the-dispatcher), [§4](../DESIGN.md#4-inputs-from-github-the-poller)).
- **Reviewers run the pull request's tests with that user's access.** Tests are the pull
  request's code. Reviewers run without a sandbox and without permission prompts; only the
  environment above hides the credentials, and files the user can read stay readable. Only the
  coordinator's own reproducers run in bubblewrap.
- **The workers' token may be able to comment on and label issues.** A Write collaborator can
  do both, unless the token itself is restricted. `coordinator go-live on` tries both with the
  workers' token and, by default (`-issue-writes refuse`), refuses to go live when either works;
  with `-issue-writes warn` it only reports it. A worker's comment is never a command, but a
  label counts whoever put it: the coordinator cannot tell who added `changes-requested`,
  `urgent`, an `owner:` label or `blocked`, and acts on them as on yours.
- **Commands are only as safe as the workers' separate identity.** A comment counts as a
  command when its author is the owner's login; anything that can use that login can command.
- **Agent identities are not per session.** Anyone who can reach the database with the app
  role's connection URL can mint a token for any agent name with `agenttoken`. All sessions of
  one agent share its token, so one can name a sibling's session id; ending a sibling's claim
  still needs that claim's fence.
- **Fencing cannot stop a git push.** A released session that keeps running could still push to
  its branch. The dispatcher ends sessions whose claim has closed, and a new claim of the issue
  gets a new branch, so the old branch is never linked to it.
- **`ready` approvals trust the agent's identity.** Only agents in
  `coordinator.intake.ready_agents` may create a task straight in Todo; a session worked by hand
  under the same identity cannot be told apart.
- **The status page has no login.** Anyone who reaches it through a name in
  `server.status_hosts` sees the claims, sessions and outbox errors.
- **One user's logins.** Workers use the Claude Code and Codex logins of the runner's user; only
  that user can renew them. A revoked Claude login whose local state still says logged in is not
  seen until a session fails ([DESIGN.md §8](../DESIGN.md#8-budget-readings-gate-logins-sessions)).

[DESIGN.md, What v1 leaves out](../DESIGN.md#what-v1-leaves-out) lists the rest: one instance,
one outbox worker, no webhooks.
