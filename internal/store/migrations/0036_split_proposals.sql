-- Split proposals for size L issues: the coordinator asks the runner to draft sub-issues (a
-- text-only Claude Code call, as the drafter's own Unix user), posts them as a comment, and creates
-- them through intake when the owner says /split-ok. One row per issue.
create table split_proposals (
    repo        text not null,
    issue       int  not null,
    state       text not null default 'requested'
                check (state in ('requested', 'proposed', 'approved', 'applied', 'failed')),
    attempts    int  not null default 0,
    taken_at    timestamptz,
    tasks       jsonb,          -- the proposed sub-issues
    created     jsonb not null default '[]', -- issue numbers made so far, by task index
    error       text,
    created_at  timestamptz not null default now(),
    proposed_at timestamptz,
    approved_at timestamptz,
    applied_at  timestamptz,
    primary key (repo, issue)
);
select secure_tables();
