-- Landing requests one merge-of-base attempt per reviewed head. A failed attempt is
-- retained so it cannot restart forever on the same head.
alter table claims add column merge_requested_head text;
alter table claims add column merge_attempted_head text;
alter table claims drop constraint claims_fix_reason_check;
alter table claims add constraint claims_fix_reason_check
    check (fix_reason in ('changes', 'conflict', 'checks', 'merge'));

-- A verified merge of the base after a clean review has a delta review without
-- consuming the review loop's rounds.
alter table reviews add column merge_only boolean not null default false;
