-- When the workers' GitHub token expires, as the runner last read it from GitHub: the dispatcher
-- warns the owner ahead of it.
alter table runner_syncs add column worker_token_expires timestamptz;
