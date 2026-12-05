-- The dispatcher (DESIGN §9): what the coordinator asks the runner (which runs as the owner
-- on its machine) to do for a session, one row per action and session; and what the runner last saw of
-- each session it runs.
create table dispatches (
    id          bigint generated always as identity primary key,
    session_id  uuid   not null references sessions (id),
    kind        text   not null check (kind in ('start', 'end', 'cleanup')),
    payload     jsonb  not null,
    state       text   not null default 'pending' check (state in ('pending', 'taken', 'done', 'failed')),
    attempts    int    not null default 0,
    next_at     timestamptz not null default now(), -- a retry waits until then
    taken_at    timestamptz,
    done_at     timestamptz,
    error       text,
    created_at  timestamptz not null default now(),
    unique (session_id, kind)
);
create index dispatches_open on dispatches (state, next_at) where state in ('pending', 'taken');
alter table sessions add column activity text check (activity in ('busy', 'idle')),
                     add column activity_at timestamptz;
select secure_tables();
