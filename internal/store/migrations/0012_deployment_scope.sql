-- Where a running coordinator may write.

-- secure_tables() now secures the tables of the schema being migrated (a live server and the
-- test suite use different schemas), not only public's.
create or replace function secure_tables() returns void language plpgsql as $$
declare
    t text;
begin
    for t in
        select c.relname
          from pg_class c join pg_namespace n on n.oid = c.relnamespace
         where n.nspname = current_schema() and c.relkind in ('r', 'p')
           and c.relowner = (select datdba from pg_database where datname = current_database())
    loop
        execute format('alter table %I enable row level security', t);
        if not exists (select 1 from pg_policy where polrelid = t::regclass and polname = 'app_all') then
            execute format('create policy app_all on %I to %I using (true) with check (true)',
                           t, current_database() || '_app');
        end if;
        if not exists (select 1 from pg_policy where polrelid = t::regclass and polname = 'ro_read') then
            execute format('create policy ro_read on %I for select to %I using (true)',
                           t, current_database() || '_ro');
        end if;
    end loop;
end $$;
revoke execute on function secure_tables() from public;

-- The deployment this schema belongs to: one row, written by the server at start and touched
-- while it runs. The test helpers refuse a database where one was touched lately.
create table deployment (
    id      text primary key,
    seen_at timestamptz not null default now()
);
create unique index deployment_one_row on deployment ((true));

-- Every outbox row is stamped with the deployment of the transaction that wrote it; a worker
-- delivers only its own deployment's rows.
alter table outbox add column deployment text default nullif(current_setting('coordinator.deployment', true), '');

-- held: outside the write scope, recorded as what would have been written, never sent.
alter table outbox drop constraint outbox_state_check;
alter table outbox add constraint outbox_state_check check (state in ('pending', 'inflight', 'done', 'dead', 'held'));

-- write_allowed(repo, number): may this deployment write to that issue or PR (number 0: create a
-- new issue there)? The scope is the transaction's coordinator.write_scope, a JSON list of
-- {"repository": "owner/name", "only_label": "e2e-test"?}. Unset (tests only): anything. A
-- repository not listed: nothing. With only_label: new issues, the issues this coordinator
-- created (intake), issues carrying the label, and the PRs of claims on those issues.
create function write_allowed(r text, n int) returns boolean language sql stable as $$
  select case when nullif(current_setting('coordinator.write_scope', true), '') is null then true
  else exists (
    select 1 from jsonb_array_elements(current_setting('coordinator.write_scope', true)::jsonb) e
     where lower(e->>'repository') = lower(r)
       and (e->>'only_label' is null
            or coalesce(n, 0) = 0
            or exists (select 1 from intake k where k.repo = r and k.issue_number = n)
            or exists (select 1 from issues i where i.repo = r and i.number = n and (e->>'only_label') = any(i.labels))
            or exists (select 1 from pull_requests p join claims c on c.repo = p.repo and c.branch = p.head_ref
                        where p.repo = r and p.number = n
                          and (exists (select 1 from intake k where k.repo = c.repo and k.issue_number = c.issue)
                               or exists (select 1 from issues i where i.repo = c.repo and i.number = c.issue
                                                                  and (e->>'only_label') = any(i.labels))))))
  end
$$;

select secure_tables();
