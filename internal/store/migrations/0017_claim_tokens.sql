-- The per-session ceiling: what a claim's sessions have used, when it was counted, and when
-- the session was told to wrap up; and per claim and tool session, its count when the claim first
-- saw it (baseline) and now (latest): a claim is charged only what its sessions used since.
alter table claims add column tokens bigint, add column tokens_at timestamptz, add column wrap_up_at timestamptz;
create table claim_session_tokens (
    claim_id  uuid   not null references claims (id),
    session   text   not null, -- <tool>-<tool session id>
    baseline  bigint not null,
    latest    bigint not null,
    seen_at   timestamptz not null default now(),
    primary key (claim_id, session)
);
select secure_tables();
