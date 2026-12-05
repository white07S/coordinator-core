-- The owner's approval of an issue for Todo: `/ready`, or submit_task's `ready`. An issue
-- moved to Todo with one skips the grace for unassigned issues: claim_next takes it in the next round. `via` says how the approval came
-- (ready-command, or the API's via: planning session, lead, split-ok); `ref` links the owner's words; `outbox_key`
-- is the Status write that moves it, so the mark counts for that move only.
create table ready_marks (
    repo  text        not null,
    issue int         not null,
    at    timestamptz not null default now(),
    via   text        not null,
    ref   text        not null default '',
    outbox_key text   not null,
    primary key (repo, issue, at)
);

select secure_tables();
