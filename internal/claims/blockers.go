package claims

// The one rule for which blockers an issue has: the union of the issues its "Blocked by" dependency
// links name and those its text names. The claimer, /ready, splits, the unblock sweep and
// reconcile all ask it here.

// textBlockersSQL is the rows (repo, number) that the body of the issue i names on the first line
// under its form's last "### Blocked by" heading (#12, owner/name#12, or a GitHub issue or pull
// request link). Numbers have at most nine digits. A repository takes the spelling the mirror or a
// link knows it by, as GitHub does not distinguish case; the issue itself is no blocker.
const textBlockersSQL = `select coalesce(
	         (select k.repo from issues k where lower(k.repo) = lower(t.repo) and k.number = t.number limit 1),
	         (select k.blocker_repo from dependencies k
	           where lower(k.blocker_repo) = lower(t.repo) and k.blocker_issue = t.number limit 1),
	         t.repo) as repo, t.number
	  from (select coalesce(ref[1], ref[3], i.repo) as repo, coalesce(ref[2], ref[4])::int as number
	          from (select substring(m[1] from '[^ \t\r\n][^\n]*') as line
	                  from regexp_matches(i.body, '^### Blocked by[ \t\r]*(?:\n|$)(` + sectionLines + `)', 'gn')
	                  with ordinality x(m, k) order by k desc limit 1) s,
	               regexp_matches(s.line,
	                 '(?:^|[^A-Za-z0-9_./[-])(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([0-9]{1,9})(?![0-9])' ||
	                 '|github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/(?:issues|pull)/([0-9]{1,9})(?![0-9])', 'g') ref) t
	 where not (lower(t.repo) = lower(i.repo) and t.number = i.number)`

// IssueBlockersSQL is one row for each blocker of the issue i (an outer row of issues):
//   - brepo, bnum: the blocker;
//   - linked: a dependency link names it;
//   - closed: it is known to be closed, by the mirror when it holds the blocker, else by what the
//     dependency links last saw of it (a link's own reading, or for a blocker only the text names
//     the freshest reading of any link); one known to neither is not closed. A link to what the
//     mirror holds as a pull request never closes;
//   - closed_at: when, if known;
//   - fresh: the issue's links were read after the closure was observed. A blocker only the text
//     names has no link to read, and is fresh.
const IssueBlockersSQL = `select r.brepo, r.bnum, r.linked,
	       coalesce(case when m.repo is not null then m.state = 'closed' and not (r.linked and m.is_pr)
	                     else e.blocker_state = 'closed' end, false) as closed,
	       case when m.repo is not null then m.closed_at else e.blocker_closed_at end as closed_at,
	       not r.linked or coalesce(e.read_started_at >
	           case when m.repo is not null then m.state_observed_at else e.observed_at end, false) as fresh
	  from (select u.brepo, u.bnum, bool_or(u.linked) as linked
	          from (select l.blocker_repo as brepo, l.blocker_issue as bnum, true as linked
	                  from dependencies l where l.repo = i.repo and l.issue = i.number
	                 union all
	                select t.repo, t.number, false from (` + textBlockersSQL + `) t) u
	         group by u.brepo, u.bnum) r
	  left join issues m on m.repo = r.brepo and m.number = r.bnum
	  left join lateral (select d.blocker_state, d.blocker_closed_at, d.read_started_at, d.observed_at
	          from dependencies d
	         where d.blocker_repo = r.brepo and d.blocker_issue = r.bnum
	           and case when r.linked then d.repo = i.repo and d.issue = i.number else d.blocker_state <> 'unknown' end
	         order by d.blocker_updated_at desc nulls last limit 1) e on true`

// OpenBlockersSQL is the rows (brepo, bnum) of the blockers of the issue i that are not known to be
// closed: any one of them holds the issue.
const OpenBlockersSQL = `select o.brepo, o.bnum from (` + IssueBlockersSQL + `) o where not o.closed`
