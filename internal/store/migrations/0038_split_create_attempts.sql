-- Split proposals: how often creating the sub-issues of an approved split met a
-- refusal that may pass (the write scope, the mirror); after a few, the split fails.
alter table split_proposals add column create_attempts int not null default 0;
