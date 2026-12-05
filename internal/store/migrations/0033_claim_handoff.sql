-- A worker's commit that touches .github/workflows, handed to a maintainer to push: the worker
-- token has no workflow scope. The claim waits in review with no pull request until the maintainer's
-- pull request from its branch is open (prflow pairs it then).
alter table claims add column handoff_sha text, add column handoff_at timestamptz;
