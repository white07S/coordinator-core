-- Switches the owner throws at run time, without a deploy (go-live kit): `dispatcher` on lets the
-- dispatcher start new sessions (with coordinator.dispatcher.enabled in the configuration); no
-- row, or off, starts none. Who threw it, when and why are kept.
create table switches (
    name    text primary key,
    is_on   boolean not null,
    at      timestamptz not null default now(),
    by_whom text not null,
    reason  text not null default ''
);
select secure_tables();
