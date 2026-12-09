-- A review's request for changes that no fix round has taken up yet. A round that ends after
-- the request was made does not bar it: its label may be older than that end.
alter table claims add column fix_owed boolean not null default false;
