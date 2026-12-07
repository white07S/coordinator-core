-- Attribute an answer to its session so later reviews can compare amendment receipts.
alter table review_findings add column answered_session_id uuid references sessions(id) on delete set null;
