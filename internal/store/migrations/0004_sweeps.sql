-- Decisions survive mirror rebuilds and outbox retention. Inserting a cause and enqueuing its
-- effects is one transaction; the primary key arbitrates concurrent sweeps.
create table sweep_decisions (
    cause text primary key,
    repo text not null,
    issue int not null,
    decided_at timestamptz not null default now()
);

-- Preserve the first observation of a state/closure across overlap reads and rebuilds.
alter table issues
    add column closed_at timestamptz,
    add column state_observed_at timestamptz not null default now();
alter table dependencies
    add column blocker_state text not null default 'unknown',
    add column blocker_updated_at timestamptz,
    add column blocker_closed_at timestamptz,
    add column read_started_at timestamptz;

-- Each watched repository establishes its own first-sweep floor, including empty repositories.
create table sweep_baselines (
    repo text primary key,
    started_at timestamptz not null default now()
);

select secure_tables();
