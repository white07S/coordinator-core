-- Keep amendment text in review_loops; attach its source and delivery receipts by position.
create table review_amendment_sources (
    repo text not null,
    pull integer not null,
    n integer not null check (n > 0),
    url text not null,
    primary key (repo, pull, n),
    foreign key (repo, pull) references review_loops(repo, pull) on delete cascade
);

create table review_amendment_deliveries (
    repo text not null,
    pull integer not null,
    n integer not null check (n > 0),
    session_id uuid not null references sessions(id) on delete cascade,
    delivered_at timestamptz not null default clock_timestamp(),
    via text not null check (via in ('prompt', 'heartbeat')),
    primary key (repo, pull, n, session_id),
    foreign key (repo, pull) references review_loops(repo, pull) on delete cascade
);

select secure_tables();
