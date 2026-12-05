-- The test database CI runs against: three roles (the owner runs the migrations, the app reads
-- and writes, a read-only role reads), on Postgres behind PgBouncer. The passwords exist only
-- inside the CI job.
create role coordinator_test_owner login password 'ci-owner';
create role coordinator_test_app login password 'ci-app';
create role coordinator_test_ro login password 'ci-ro';
create database coordinator_test owner coordinator_test_owner;
\connect coordinator_test
grant usage on schema public to coordinator_test_app, coordinator_test_ro;
grant create on schema public to coordinator_test_owner;
alter default privileges for role coordinator_test_owner in schema public
    grant select, insert, update, delete on tables to coordinator_test_app;
alter default privileges for role coordinator_test_owner in schema public
    grant select on tables to coordinator_test_ro;
alter default privileges for role coordinator_test_owner in schema public
    grant select, update, usage on sequences to coordinator_test_app;
alter default privileges for role coordinator_test_owner in schema public
    grant select on sequences to coordinator_test_ro;
