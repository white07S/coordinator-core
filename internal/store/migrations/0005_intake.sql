-- Accepted intake is durable intent, not an issue mirror. Creation runs through the outbox;
-- followups_enqueued and those writes commit together after creation has returned its ids.
create table intake (
    request_id uuid primary key references requests(request_id),
    repo text not null,
    task jsonb not null,
    creation_key text not null unique references outbox(idem_key),
    issue_number int,
    issue_id bigint,
    node_id text,
    followups_enqueued boolean not null default false,
    created_at timestamptz not null default now()
);

-- Reserved edges augment the dependency mirror until GitHub has delivered AND the poller has
-- observed them. Request nodes give tasks an identity before GitHub allocates their numbers.
create table intake_edges (
    request_id uuid not null references intake(request_id),
    blocker text not null,
    primary key(request_id, blocker)
);

select secure_tables();
