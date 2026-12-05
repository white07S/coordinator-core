-- The daily digest's spend: each claim's token count when the last digest went out,
-- so the next reports what was spent since, not the claim's running total again.
create table digest_tokens (
    claim_id uuid primary key references claims (id),
    tokens   bigint not null,
    at       timestamptz not null default now()
);
select secure_tables();
