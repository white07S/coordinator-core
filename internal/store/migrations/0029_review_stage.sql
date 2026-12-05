-- The review stage (DESIGN §9 "The review stage"): every worker pull request with green
-- checks gets an independent, read-only review of its head by a fresh session of the other
-- provider; its findings are answered by the worker, disputes are settled by evidence (the
-- reviewer's reproducer, run by the coordinator), by one arbiter, or by the owner; and a loop
-- that does not converge stops for the owner.

-- One row per reviewer or arbiter session's task. A review: one per (pull request, head). An
-- arbiter: at most one per finding (created below; its foreign key follows the findings table).
create table reviews (
    id                uuid primary key default gen_random_uuid(),
    kind              text not null default 'review' check (kind in ('review', 'arbiter')),
    repo              text not null,
    pull              integer not null,
    issue             integer not null,
    claim_id          uuid not null references claims(id),
    head_sha          text not null,
    base_ref          text not null,
    -- The round of the pull request's review loop (1, 2, 3; an arbiter: the round it decides in).
    round             integer not null default 1,
    -- Round 2+: the head the last round reviewed, and the files changed since (the delta).
    last_head         text,
    delta_files       jsonb,
    -- The author's provider (the worker's) and the reviewer's: never the same (cross-model
    -- always). An arbiter is of the reviewer's provider, so also never the author's.
    author_provider   text not null check (author_provider in ('claude', 'codex')),
    reviewer_provider text not null check (reviewer_provider in ('claude', 'codex')),
    -- waiting: for the reviewer's provider (budget, login, a free place); running: its session
    -- works; posted: its answer is in; superseded: a newer head (or the claim closed); failed:
    -- three sessions ended without an answer, or one reached the token ceiling.
    state             text not null default 'waiting'
                      check (state in ('waiting', 'running', 'posted', 'superseded', 'failed')),
    attempts          integer not null default 0,
    session_id        uuid references sessions(id),
    model             text,
    -- The tool's bearer token for the running session: only its SHA-256.
    token_hash        bytea unique,
    -- The SPEC the session was given (the issue's sections and the owner's amending comments):
    -- a blocking finding's spec quote must be in it.
    spec              text not null default '',
    -- A review's answer: verdict, what it ran, an optional question for the owner; then, after it
    -- read the description, its notes on claims the diff does not bear out. An arbiter's: upheld,
    -- dropped or spec_unclear, with the reason.
    verdict           text check (verdict in ('clean', 'changes', 'upheld', 'dropped', 'spec_unclear')),
    checked           text,
    spec_unclear      text,
    notes             jsonb,
    -- The review's findings as sent, applied to review_findings only when the review is posted.
    submission        jsonb,
    reason            text,
    pr_body           text not null default '',
    failed_reason     text,
    waiting_since     timestamptz not null default now(),
    started_at        timestamptz,
    answered_at       timestamptz,
    posted_at         timestamptz,
    created_at        timestamptz not null default now(),
    check (author_provider <> reviewer_provider),
    check (verdict is null or (kind = 'review') = (verdict in ('clean', 'changes')))
);
create unique index reviews_head on reviews (repo, pull, head_sha) where kind = 'review';
create index reviews_open on reviews (state) where state in ('waiting', 'running');

-- A finding of a review, numbered per pull request (F1, F2, ...: the owner's /uphold n and
-- /drop n name it). Open until a later round finds it fixed, evidence or the arbiter drops it,
-- or the owner decides; a decision is final for the pull request.
create table review_findings (
    id             uuid primary key default gen_random_uuid(),
    repo           text not null,
    pull           integer not null,
    n              integer not null,
    review_id      uuid not null references reviews(id),
    round          integer not null,
    severity       text not null check (severity in ('blocking', 'note')),
    file           text not null default '',
    line           integer,
    claim          text not null,
    proof_kind     text check (proof_kind in ('reproducer', 'spec', 'rule')),
    proof          text,
    command        text,           -- a reproducer's command, run by the coordinator on a dispute
    suggested_fix  text,
    fingerprint    text not null,  -- file + rule/proof + claim: the same finding is never raised again once settled
    -- open: stands (a decision of upheld keeps it open until fixed); fixed: a later round found
    -- it fixed; dropped: evidence, the arbiter or the owner dropped it; spec_unclear: the
    -- arbiter could not decide from the SPEC, the owner decides.
    state          text not null default 'open' check (state in ('open', 'fixed', 'dropped', 'spec_unclear')),
    closed_round   integer,
    -- The worker's answer: fixed (with its commit) or disputed (with its reason and evidence).
    answer         text check (answer in ('fixed', 'disputed')),
    answer_commit  text,
    answer_reason  text,
    answer_evidence text,
    answered_at    timestamptz,
    -- A decision on a dispute or by the owner: final for this pull request.
    decision       text check (decision in ('upheld', 'dropped')),
    decided_by     text check (decided_by in ('evidence', 'arbiter', 'owner')),
    decision_reason text,
    decided_at     timestamptz,
    created_at     timestamptz not null default now(),
    unique (repo, pull, n),
    check ((severity = 'blocking') = (proof_kind is not null and proof is not null))
);
create index review_findings_pull on review_findings (repo, pull);

alter table reviews add column finding_id uuid references review_findings(id);
-- At most one arbitration per finding.
create unique index reviews_one_arbiter on reviews (finding_id) where kind = 'arbiter';

-- A pull request's review loop: how many rounds ran, the head the last one reviewed, and
-- whether it stopped for the owner (stuck: a detector tripped or the rounds ran out). The
-- owner's /review grants one more round.
create table review_loops (
    repo          text not null,
    pull          integer not null,
    rounds        integer not null default 0,
    max_rounds    integer not null default 3,
    last_head     text,
    stuck_at      timestamptz,
    stuck_reason  text,
    -- The owner's /spec amendments, read into every later SPEC of this pull request.
    amendments    text[] not null default '{}',
    -- When the review stage itself asked the worker for changes (changes-requested); cleared when
    -- the label goes. Only such a request is the coordinator's to take back.
    requested_at  timestamptz,
    -- Whether the claim has shown the label since that request (delivered and mirrored): only
    -- then does its absence mean someone took it off.
    requested_seen boolean not null default false,
    primary key (repo, pull)
);

-- A reproducer the coordinator runs, through the runner, on a disputed finding: on the pull
-- request's head, in a fresh read-only worktree. It fails: the finding stands; it passes: dropped.
create table reproductions (
    id          uuid primary key default gen_random_uuid(),
    finding_id  uuid not null unique references review_findings(id),
    repo        text not null,
    pull        integer not null,
    head_sha    text not null,
    command     text not null,
    state       text not null default 'pending' check (state in ('pending', 'taken', 'done')),
    taken_at    timestamptz,
    exit_code   integer,
    output      text,
    done_at     timestamptz,
    created_at  timestamptz not null default now()
);

-- A dispatcher session that reviews or arbitrates (and holds no claim).
alter table sessions add column review_id uuid references reviews(id);

select secure_tables();
