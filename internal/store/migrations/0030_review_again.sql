-- Reviewing again (`coordinator review-again`, on the owner's word).
-- A review set aside no longer reserves its head: only a review not superseded does.
drop index reviews_head;
create unique index reviews_head on reviews (repo, pull, head_sha) where kind = 'review' and state <> 'superseded';
-- The findings of a review set aside are withdrawn: kept (their numbers stay theirs, as the
-- posted review named them), neither open nor settled, so the new review may raise them again.
alter table review_findings drop constraint review_findings_state_check;
alter table review_findings add constraint review_findings_state_check
    check (state in ('open', 'fixed', 'dropped', 'spec_unclear', 'withdrawn'));
-- Which review asked the worker for changes (requested_at): only that review's undoing takes
-- its request back.
alter table review_loops add column requested_by uuid;
