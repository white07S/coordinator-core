-- `labels` is what the coordinator decides by: the issue's labels as if the workers' account had
-- never changed one (github.TrustedLabels). `github_labels` is what GitHub shows, for the writes
-- that compare the mirror with it. `labels_read_at` says when the issue's label history was last
-- read to make `labels`; null (every issue at this migration) means it has not been, and the
-- poller reads it before `labels` is trusted again.
alter table issues add column github_labels text[] not null default '{}';
alter table issues add column labels_read_at timestamptz;
update issues set github_labels = labels;
