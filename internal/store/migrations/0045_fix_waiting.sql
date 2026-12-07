-- Why the last changes round did not meet the request, written when it was abandoned: findings
-- answered or dropped later do not change it. Read only while fix_abandoned_at is set.
alter table claims add column fix_waiting text check (fix_waiting in ('unstarted', 'unpushed', 'unanswered'));
