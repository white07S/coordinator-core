-- The repository a pull request's head branch lives in: a fork's PR with a claim's branch name is
-- not the claim's work.
alter table pull_requests add column head_repo text;
select secure_tables();
