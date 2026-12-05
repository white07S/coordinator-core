-- The model policy: a session's effort, and where its model came from (issue, policy,
-- default), beside sessions.model ("" for the tool's own default).
alter table sessions add column effort text, add column model_from text;
