-- A request id answers only the call it was made for: the same id with other arguments is refused
-- rather than answered with another call's result.
alter table requests add column args_hash text not null default '';

select secure_tables();
