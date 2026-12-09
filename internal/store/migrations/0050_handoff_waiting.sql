-- A fix round's commit that changes .github/workflows waits for a maintainer's push to the open
-- pull request's branch. `handoff_waiting` is true from the hand-off until the branch's head is
-- `handoff_sha`; a first round's hand-off (no pull request yet) is told by `handoff_at` as before.
alter table claims add column handoff_waiting boolean not null default false;
