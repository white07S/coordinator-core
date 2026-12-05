-- The coordinator's own state (docs/DESIGN.md). GitHub keeps the work itself; these tables keep
-- what GitHub has no place for, and can be rebuilt from it where the design says so.

-- Row security on every table the database owner owns, with two policies:
-- the app role may do everything, the read-only role may read. Role names follow the database's
-- name (<database>_app, <database>_ro), so the same migration serves prod, test and CI.
-- Idempotent: every later migration that adds a table ends with `select secure_tables();`.
create function secure_tables() returns void language plpgsql as $$
declare
    t text;
begin
    for t in
        select c.relname
          from pg_class c join pg_namespace n on n.oid = c.relnamespace
         where n.nspname = 'public' and c.relkind in ('r', 'p')
           and c.relowner = (select datdba from pg_database where datname = current_database())
    loop
        execute format('alter table %I enable row level security', t);
        if not exists (select 1 from pg_policy where polrelid = t::regclass and polname = 'app_all') then
            execute format('create policy app_all on %I to %I using (true) with check (true)',
                           t, current_database() || '_app');
        end if;
        if not exists (select 1 from pg_policy where polrelid = t::regclass and polname = 'ro_read') then
            execute format('create policy ro_read on %I for select to %I using (true)',
                           t, current_database() || '_ro');
        end if;
    end loop;
end $$;
revoke execute on function secure_tables() from public;

-- Agents that talk to the MCP server. The token itself is never stored, only its SHA-256.
create table agents (
    name        text primary key,
    provider    text not null check (provider in ('claude', 'codex', 'other')),
    token_hash  bytea not null unique,
    created_at  timestamptz not null default now(),
    disabled_at timestamptz
);

-- One row per provider. The budget gate locks it (FOR UPDATE) so that concurrent claims decide
-- one after the other (DESIGN §2).
create table providers (
    name text primary key check (name in ('claude', 'codex'))
);
insert into providers (name) values ('claude'), ('codex');

-- One row per issue the coordinator writes for. Locked before outbox ids are taken, so ids follow
-- commit order per issue; `generation` keys convergent field writes (DESIGN §1, §3).
create table issue_state (
    repo       text   not null,
    issue      int    not null,
    generation bigint not null default 0,
    primary key (repo, issue)
);

-- Worker and owner sessions. A dispatcher writes `starting` before it starts anything (intent
-- before effect, DESIGN §6).
create table sessions (
    id              uuid primary key default gen_random_uuid(),
    agent           text not null references agents (name),
    provider        text not null check (provider in ('claude', 'codex', 'other')),
    model           text,
    repo            text,
    issue           int,
    worktree        text,
    tmux_name       text,
    remote_name     text,
    thread_id       text,
    pid             int,
    transcript_path text,
    started_by      text not null check (started_by in ('dispatcher', 'owner')),
    state           text not null check (state in ('starting', 'running', 'ended', 'failed', 'dead')),
    created_at      timestamptz not null default now(),
    last_seen_at    timestamptz,
    ended_at        timestamptz,
    end_reason      text,
    check ((state in ('ended', 'failed', 'dead')) = (ended_at is not null))
);

-- Fencing tokens only grow. Together with the claim id they identify one session's hold on an
-- issue (DESIGN §2).
create sequence fence_seq;

create table claims (
    id               uuid primary key default gen_random_uuid(),
    repo             text not null,
    issue            int  not null,
    agent            text not null references agents (name),
    session_id       uuid references sessions (id),
    state            text not null check (state in ('working', 'review')),
    fence            bigint not null default nextval('fence_seq'),
    branch           text,
    lease_until      timestamptz,
    opened_at        timestamptz not null default now(),
    last_activity_at timestamptz not null default now(),
    closed_at        timestamptz,
    close_reason     text,
    -- an open claim that is working has a lease; one in review has none
    check (closed_at is not null or (state = 'working') = (lease_until is not null)),
    check ((closed_at is null) = (close_reason is null))
);
-- At most one open claim per issue, and per session.
create unique index claims_one_open_per_issue on claims (repo, issue) where closed_at is null;
create unique index claims_one_open_per_session on claims (session_id)
    where closed_at is null and session_id is not null;

-- MCP calls that change something, by the caller's request id: a retry returns the stored result
-- (DESIGN §2). Inserted with a plain INSERT, never ON CONFLICT.
create table requests (
    request_id uuid primary key,
    session_id uuid references sessions (id),
    agent      text not null,
    method     text not null,
    result     jsonb not null,
    created_at timestamptz not null default now()
);

-- Writes owed to GitHub (DESIGN §3).
create table outbox (
    id              bigint generated always as identity primary key,
    order_key       text not null,
    idem_key        text not null unique,
    kind            text not null,
    payload         jsonb not null,
    state           text not null default 'pending' check (state in ('pending', 'inflight', 'done', 'dead')),
    attempts        int not null default 0,
    next_attempt_at timestamptz not null default now(),
    lease_owner     uuid,
    lease_until     timestamptz,
    outcome_unknown boolean not null default false,
    last_error      text,
    created_at      timestamptz not null default now(),
    done_at         timestamptz,
    result          jsonb,
    -- a row in flight has a holder and a lease (the pre-send renewal matches both); no other has
    check ((state = 'inflight') = (lease_owner is not null)),
    check ((state = 'inflight') = (lease_until is not null)),
    check ((state = 'done') = (done_at is not null))
);
create index outbox_open on outbox (order_key, id) where state <> 'done';

-- The last confirmed write of each mirrored field: reconcile tells lag from someone else's edit
-- with it. `written_at` is GitHub's clock (the reply's Date header), DESIGN §1.
create table field_writes (
    repo          text not null,
    issue         int  not null,
    field         text not null,
    written_value text not null,
    written_at    timestamptz not null,
    primary key (repo, issue, field)
);

-- Events from GitHub handled once (DESIGN §4): comment id, review id, event id, `pr:<n>:merged`.
create table inbox (
    source     text not null,
    source_id  text not null,
    handled_at timestamptz not null default now(),
    primary key (source, source_id)
);

-- The poller's position per repository and stream.
create table cursors (
    repo       text not null,
    stream     text not null,
    since      timestamptz,
    etag       text,
    updated_at timestamptz not null default now(),
    primary key (repo, stream)
);

-- The leader lease (DESIGN §3). Its one row exists from the start, so the takeover UPDATE always
-- has a row to match.
create table leader (
    name        text primary key,
    holder      uuid,
    fence       bigint not null default 0,
    lease_until timestamptz not null default '-infinity'
);
insert into leader (name) values ('main');

-- Locked by intake while it checks a new "Blocked by" edge for a cycle (DESIGN §5).
create table graph_lock (
    id int primary key check (id = 1)
);
insert into graph_lock (id) values (1);

-- The mirror of "Blocked by" links (GitHub is the authority; rebuilt from it on start).
create table dependencies (
    repo          text not null,
    issue         int  not null,
    blocker_repo  text not null,
    blocker_issue int  not null,
    observed_at   timestamptz not null default now(),
    primary key (repo, issue, blocker_repo, blocker_issue)
);

-- Usage readings as read from the usage folder (usage.dir). A missing window has no row.
create table usage_readings (
    id             bigint generated always as identity primary key,
    provider       text not null references providers (name),
    window_name    text not null,
    window_minutes int,
    used_percent   numeric(5, 2) not null check (used_percent between 0 and 100),
    resets_at      timestamptz,
    measured_at    timestamptz not null,
    read_at        timestamptz not null default now()
);
create index usage_readings_latest on usage_readings (provider, window_name, measured_at desc);

-- Spend per session and model.
create table ledger (
    id          bigint generated always as identity primary key,
    session_id  uuid not null references sessions (id),
    provider    text not null,
    model       text,
    tokens      bigint not null check (tokens >= 0),
    recorded_at timestamptz not null default now()
);

-- What the coordinator decided and why, for the owner and the digest.
create table audit_log (
    id     bigint generated always as identity primary key,
    at     timestamptz not null default now(),
    actor  text not null,
    action text not null,
    repo   text,
    issue  int,
    detail jsonb not null default '{}'
);

select secure_tables();
