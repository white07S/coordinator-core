-- A claim's pull request whose checks failed on its branch's head after its worker's session
-- ended: when that was first seen and on which head (null: not red, or not known), when the
-- checks were last read, when the last checks round ended (pushed or abandoned), and how many
-- checks rounds the claim has had (they are bounded).
alter table claims add column checks_red_at timestamptz;
alter table claims add column checks_red_head text;
alter table claims add column checks_checked_at timestamptz;
alter table claims add column checks_round_ended_at timestamptz;
alter table claims add column checks_rounds integer not null default 0;
-- The failed checks a checks round was started for (name, title, summary, url), for its prompt.
alter table claims add column checks_failures jsonb;
-- A fix round may now be for failed checks too.
alter table claims drop constraint claims_fix_reason_check;
alter table claims add constraint claims_fix_reason_check check (fix_reason in ('changes', 'conflict', 'checks'));
