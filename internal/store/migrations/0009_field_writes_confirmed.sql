-- When a field write was confirmed, by the database's clock. written_at stays GitHub's clock (the
-- reply's Date), for ordering against GitHub's own timestamps; durations such as reconcile's
-- settle time are measured with confirmed_at against now(), one clock (DESIGN §1).
alter table field_writes add column confirmed_at timestamptz not null default now();

select secure_tables();
