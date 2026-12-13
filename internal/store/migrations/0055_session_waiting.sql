-- A session's activity may be 'waiting': its turn has ended, and only background work it started
-- keeps it alive.
alter table sessions drop constraint sessions_activity_check,
                     add constraint sessions_activity_check check (activity in ('busy', 'idle', 'waiting'));
