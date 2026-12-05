package store

import "strings"

// WriteAllowedSQL is the write scope (DESIGN §3) as an SQL condition on an issue or pull request:
// may this deployment write to repo's number (0: create a new issue there)? repo and number are
// SQL expressions of the calling query (a column, a parameter). The scope is the transaction's
// coordinator.write_scope, a JSON list of {"repository", "only_label"?}: unset (the test suite)
// anything; a repository not listed, nothing; with only_label, new issues, the issues the
// coordinator created (intake), the issues carrying the label, and the pull requests (from the
// repository itself, not a fork) of claims on those.
//
// It is a condition to embed, not a database function: a function with subqueries cannot be
// inlined, so it would run as a separate query for every row, each possibly JIT-compiled on
// tables never analyzed (JIT is off, see tx.go). Embedded, it is planned and run as part of the
// statement.
func WriteAllowedSQL(repo, number string) string {
	return strings.NewReplacer("{repo}", repo, "{number}", number).Replace(`(
  nullif(current_setting('coordinator.write_scope', true), '') is null
  or exists (
    select 1 from jsonb_array_elements(current_setting('coordinator.write_scope', true)::jsonb) ws
     where lower(ws->>'repository') = lower({repo})
       and (ws->>'only_label' is null
            or coalesce({number}, 0) = 0
            or exists (select 1 from intake wk where wk.repo = {repo} and wk.issue_number = {number})
            or exists (select 1 from issues wi where wi.repo = {repo} and wi.number = {number}
                                                and (ws->>'only_label') = any(wi.labels))
            or exists (select 1 from pull_requests wp join claims wc on wc.repo = wp.repo and wc.branch = wp.head_ref
                        where wp.repo = {repo} and wp.number = {number} and lower(wp.head_repo) = lower(wp.repo)
                          and (exists (select 1 from intake wk2 where wk2.repo = wc.repo and wk2.issue_number = wc.issue)
                               or exists (select 1 from issues wi2 where wi2.repo = wc.repo and wi2.number = wc.issue
                                                                   and (ws->>'only_label') = any(wi2.labels)))))))`)
}
