-- Duplicates: trigram similarity in the database. The extension is
-- already there on a managed server; CI's fresh database gets it here (a trusted extension the
-- database's owner may create).
create extension if not exists pg_trgm;

-- The candidate a task was accepted next to, in the grey band: its follow-ups label the new issue
-- `possible-duplicate` and name the candidate in a comment.
alter table intake add column duplicate_of jsonb;

select secure_tables();
