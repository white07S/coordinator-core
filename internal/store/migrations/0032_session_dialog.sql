-- A Claude Code dialog a worker's pane is held at: its title, as the runner last saw it
-- (null when none), or the one a start met (the session then failed). The owner is told; the
-- runner never answers it.
alter table sessions add column dialog text;
