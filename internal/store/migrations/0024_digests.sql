-- The daily digest: one row per day sent, so a day's digest goes out once (a restart, or a
-- new leader, finds it and sends nothing).
create table digests (
    day     date primary key,
    sent_at timestamptz not null default now()
);
select secure_tables();
