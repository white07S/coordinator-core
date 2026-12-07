-- Verifying a re-quoted finding: when a round keeps open a finding the worker answered fixed, one
-- more session of the reviewer's provider checks that finding alone before anything follows.
alter table reviews drop constraint reviews_kind_check;
alter table reviews add constraint reviews_kind_check check (kind in ('review', 'arbiter', 'verify'));
alter table reviews drop constraint reviews_verdict_check;
alter table reviews add constraint reviews_verdict_check
    check (verdict in ('clean', 'changes', 'upheld', 'dropped', 'spec_unclear', 'still_open', 'fixed'));
-- A verification: the posted review that quoted its finding again.
alter table reviews add column verifies uuid references reviews(id);
-- A review waiting for verifications: whether its round had closed a finding by itself.
alter table reviews add column progressed boolean;
-- The owner's /review: the next round may review the head the last one reviewed.
alter table review_loops add column review_current boolean not null default false;
