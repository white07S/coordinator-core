-- The database the coordinator runs on: three roles (the owner runs the migrations, the app reads
-- and writes, a read-only role reads the status). Change the passwords.
create role coordinator_owner login password 'change-me-owner';
create role coordinator_app login password 'change-me-app';
create role coordinator_ro login password 'change-me-ro';
create database coordinator owner coordinator_owner;
\connect coordinator
grant usage on schema public to coordinator_app, coordinator_ro;
grant create on schema public to coordinator_owner;
alter default privileges for role coordinator_owner in schema public
    grant select, insert, update, delete on tables to coordinator_app;
alter default privileges for role coordinator_owner in schema public
    grant select on tables to coordinator_ro;
alter default privileges for role coordinator_owner in schema public
    grant select, update, usage on sequences to coordinator_app;
alter default privileges for role coordinator_owner in schema public
    grant select on sequences to coordinator_ro;
