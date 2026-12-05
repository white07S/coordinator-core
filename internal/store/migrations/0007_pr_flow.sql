-- PR events retain the claim/agent/branch for a later resume.
alter table claims add column pull_number int check (pull_number > 0);
alter table claims add column changes_requested boolean not null default false;
