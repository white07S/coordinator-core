-- The weekly refactor sweep's findings, each filed once: by repository and fingerprint
-- (its files and functions), with the intake request that filed it and how intake answered.
create table refactor_findings (
    repo        text        not null,
    fingerprint text        not null,
    kind        text        not null check (kind in ('duplicate', 'long')),
    request_id  uuid        not null,
    status      text        not null, -- intake's answer: accepted_pending, created, refused, failed
    at          timestamptz not null default now(),
    primary key (repo, fingerprint)
);

select secure_tables();
