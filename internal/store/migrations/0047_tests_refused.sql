-- Whether a review session's last refused submission was a clean verdict that showed no test
-- run: when that holds for every session of a review, its loop stops for the owner.
alter table sessions add column tests_refused boolean not null default false;
