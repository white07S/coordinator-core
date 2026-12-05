-- Split proposals: a draft is asked for only after GitHub said the issue has no
-- sub-issues yet (an L issue made through intake has them already).
alter table split_proposals add column checked boolean not null default false;
