-- The dispatcher's liveness: when the runner confirmed a dispatcher session's
-- process or thread gone (a session can be ended by a sweep while its process still runs: its
-- place and its worktree are freed only once it is gone), and when each runner last synced.
alter table sessions add column gone_at timestamptz;
create table runner_syncs (
    runner  text primary key,
    at      timestamptz not null
);
select secure_tables();
