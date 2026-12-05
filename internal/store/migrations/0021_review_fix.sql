-- A review round with changes requested: the dispatcher restarts the claim's agent on its
-- branch, remembering the branch's head when it did (fix_base_sha); a later head means the fix is
-- pushed, and the coordinator removes `changes-requested` (fix_pushed_at).
alter table claims add column fix_base_sha text;
alter table claims add column fix_pushed_at timestamptz;
