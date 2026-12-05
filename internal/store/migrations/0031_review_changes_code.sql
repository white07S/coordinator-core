-- Whether the pull request changes code (any file but prose: *.md, *.txt, docs/, LICENSE, NOTICE),
-- read when its review is queued: a clean verdict on code needs the tests run.
alter table reviews add column changes_code boolean not null default true;
