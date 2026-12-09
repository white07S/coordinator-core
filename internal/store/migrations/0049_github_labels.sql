-- `labels` is what the coordinator decides by: the issue's labels as if the workers' account had
-- never changed one (github.TrustedLabels). `github_labels` is what GitHub shows, for the writes
-- that compare the mirror with it.
alter table issues add column github_labels text[] not null default '{}';
update issues set github_labels = labels;
