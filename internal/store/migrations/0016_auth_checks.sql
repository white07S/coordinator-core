-- The providers' login checks: what each check saw, with its time, for the gate, the
-- notices and the status page. One row per check; rows older than 30 days are dropped.
create table auth_checks (
    id          bigint generated always as identity primary key,
    provider    text not null references providers (name),
    checked_at  timestamptz not null,
    logged_in   boolean,          -- null: the check could not tell
    expires_at  timestamptz,      -- null: the provider gives no expiry
    works       boolean,          -- an authenticated call succeeded; null: none was made
    error       text,             -- the check's own failure, class and code only
    read_at     timestamptz not null default now(),
    unique (provider, checked_at)
);
select secure_tables();
