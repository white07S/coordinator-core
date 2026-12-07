-- The merge gate of a claim's pull request as last read (its conditions as JSON; null: it could
-- not be read), and when: the status page shows from it which pull requests are ready to land.
alter table claims add column gate_checks jsonb;
alter table claims add column gate_checked_at timestamptz;

-- The mirrored head of a pull request (null: not mirrored since this column): a recorded merge
-- gate counts only for the head it was read on.
alter table pull_requests add column head_sha text;
