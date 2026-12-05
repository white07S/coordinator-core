-- GitHub owns these rows. Conditional upserts only accept equal or newer updated_at values.
create table issues (
    repo text not null,
    number int not null,
    database_id bigint not null,
    node_id text not null,
    title text not null,
    body text not null,
    state text not null,
    labels text[] not null,
    is_pr boolean not null,
    created_at timestamptz not null,
    updated_at timestamptz not null,
    primary key (repo, number)
);

create table pull_requests (
    repo text not null,
    number int not null,
    state text not null,
    merged_at timestamptz,
    head_ref text not null,
    body text not null,
    updated_at timestamptz not null,
    primary key (repo, number)
);

create table board_items (
    board text not null,
    item_id text not null,
    repo text not null,
    number int not null,
    fields jsonb not null,
    position int not null,
    updated_at timestamptz not null,
    primary key (board, item_id)
);
create index board_items_issue on board_items (repo, number);

select secure_tables();
