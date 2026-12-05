-- write_allowed: a pull request counts as a claim's only when its head is in the claim's own
-- repository (a fork's PR with a claim's branch name is not). Otherwise as 0012.
create or replace function write_allowed(r text, n int) returns boolean language sql stable as $$
  select case when nullif(current_setting('coordinator.write_scope', true), '') is null then true
  else exists (
    select 1 from jsonb_array_elements(current_setting('coordinator.write_scope', true)::jsonb) e
     where lower(e->>'repository') = lower(r)
       and (e->>'only_label' is null
            or coalesce(n, 0) = 0
            or exists (select 1 from intake k where k.repo = r and k.issue_number = n)
            or exists (select 1 from issues i where i.repo = r and i.number = n and (e->>'only_label') = any(i.labels))
            or exists (select 1 from pull_requests p join claims c on c.repo = p.repo and c.branch = p.head_ref
                        where p.repo = r and p.number = n and lower(p.head_repo) = lower(p.repo)
                          and (exists (select 1 from intake k where k.repo = c.repo and k.issue_number = c.issue)
                               or exists (select 1 from issues i where i.repo = c.repo and i.number = c.issue
                                                                  and (e->>'only_label') = any(i.labels))))))
  end
$$;
