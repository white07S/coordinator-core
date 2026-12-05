-- What a split's sub-issues take from their parent, fixed when the owner approves it
-- (/split-ok), so that each part's request is the same on a retry: the parent's open blockers,
-- its Touches, Prefers and Layer.
alter table split_proposals add column inherit jsonb;

-- Each take's own number (a report names it): attempts may be given back (a drafter error spends
-- none), so the take is told apart by this, which only grows.
alter table split_proposals add column takes int not null default 0;
