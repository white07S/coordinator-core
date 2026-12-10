-- Why a fix round that was owed did not start: its cause was gone by then (the pull request no
-- longer conflicted, no finding was open, the checks were green). Cleared when a round starts.
alter table claims add column fix_skipped text check (fix_skipped in ('conflict', 'findings', 'checks'));
