-- Urgent work: a routine claim paused to make room for an urgent issue. Its session is
-- ended; the claim stays open, working, its lease renewed by the dispatcher, and its worktree is
-- kept; when no urgent work waits or runs for its provider, it is resumed in a new session.
alter table claims add column paused_at timestamptz;
