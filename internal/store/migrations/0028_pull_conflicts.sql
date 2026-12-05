-- A claim's pull request that GitHub reports conflicting with its base: when that was
-- first seen (null: not conflicting, or not known), when it was last asked, and why a fix round
-- runs (changes requested by the owner, or a conflict to resolve).
alter table claims add column conflict_at timestamptz;
alter table claims add column conflict_checked_at timestamptz;
alter table claims add column fix_reason text check (fix_reason in ('changes', 'conflict'));
-- When the last conflict round ended (pushed or abandoned): kept apart from the changes rounds'
-- fix_pushed_at and fix_abandoned_at, so neither kind of round hides the other's work.
alter table claims add column conflict_round_ended_at timestamptz;
-- When GitHub last said the pull request conflicts, since the last push of any round (a push
-- clears it): a conflict round and the notice need it (right after a push GitHub answers
-- "unknown" for a while).
alter table claims add column conflict_seen_at timestamptz;
