package intake

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Duplicates. A new task is compared with every open issue of
// the watched repositories and with every task accepted whose issue is not in the mirror yet:
// first by its normalised title, then by trigram similarity (pg_trgm) of title and goal together.
//
//   - the same normalised title in the same repository, or a title + goal score at or above
//     Refuse: refused, naming the existing one;
//   - the same title in another repository, or a score at or above Flag: accepted, and the new
//     issue gets `possible-duplicate` and a comment naming the candidate, for the owner
//     (`/dup-ok`, `/dup-of #n`);
//   - every score at or above Floor is logged.
//
// The score is of title and goal together, never of the title alone: short, generic titles
// ("Bump dependencies") are alike without the tasks being the same.
//
// The check runs in the accepting transaction, under graph_lock, so two duplicate submits racing
// each other are decided one after the other and the second sees the first.
type Duplicates struct {
	Refuse float64 `json:"refuse"` // default 0.8
	Flag   float64 `json:"flag"`   // default 0.5
	Floor  float64 `json:"floor"`  // default 0.3: scores logged
}

// DefaultDuplicates are the thresholds intake starts with; configuration may change them.
var DefaultDuplicates = Duplicates{Refuse: 0.8, Flag: 0.5, Floor: 0.3}

// candidate is an existing issue, or a task accepted and not yet mirrored, like the new one.
type candidate struct {
	Repo    string  `json:"repo"`
	Number  int     `json:"number,omitempty"` // 0 for a task not created yet
	Request string  `json:"request,omitempty"`
	Title   string  `json:"title"`
	Score   float64 `json:"score"`
	Exact   bool    `json:"exact,omitempty"`
	Same    bool    `json:"same_repo,omitempty"` // in the new task's repository
}

func (c candidate) ref() string {
	if c.Number == 0 {
		return "request:" + c.Request + " (" + c.Repo + ", not created yet)"
	}
	return fmt.Sprintf("%s#%d", c.Repo, c.Number)
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// normalTitle is a title compared for equality: case, punctuation and spacing do not count.
func normalTitle(s string) string {
	return strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " "))
}

// SplitAgent is the agent name under which the coordinator itself submits the sub-issues of an
// approved split (/split-ok).
const SplitAgent = "coordinator"

// canonParent is the SQL for a task's parent as owner/repo#n (a "#n" is of the task's own
// repository), so references are compared resolved, never as written.
func canonParent(task, repo string) string {
	return `(case when (` + task + `->>'parent') like '#%' then ` + repo + ` || (` + task + `->>'parent') else ` + task + `->>'parent' end)`
}

// duplicates returns the candidates scoring at or above Floor, best first. Only for the
// coordinator's own split submissions (agent SplitAgent) are the parent and the siblings
// (issues and pending tasks the coordinator submitted for the same parent, resolved) left out:
// the parts of one split are alike by nature. Anyone else naming a parent is checked as usual.
func (s *Service) duplicates(ctx context.Context, tx pgx.Tx, agent string, task Task) ([]candidate, error) {
	parent, parentRepo, parentNumber := "", "", 0
	if agent == SplitAgent && strings.TrimSpace(task.Parent) != "" {
		if ref, err := parseIssue(strings.TrimSpace(task.Parent), task.Repository); err == nil {
			parent, parentRepo, parentNumber = ref.String(), ref.Repo, ref.Number
		}
	}
	rows, err := tx.Query(ctx, `
		with cand as (
		  select i.repo, i.number, ''::text as request, i.title, `+goalOf("i.body")+` as goal
		    from issues i
		   where i.repo = any($1) and i.state = 'open' and not i.is_pr
		     and ($5 = '' or not (i.repo = $6 and i.number = $7))
		     and ($5 = '' or not exists (select 1 from intake k join requests q on q.request_id = k.request_id
		                                  left join outbox ko on ko.idem_key = k.creation_key
		                                  where k.repo = i.repo and q.agent = '`+SplitAgent+`'
		                                    -- its number from intake, or from the creation's receipt before
		                                    -- intake's follow-ups record it
		                                    and coalesce(k.issue_number, (ko.result->>'number')::int) = i.number
		                                    and `+canonParent("k.task", "k.repo")+` = $5))
		  union all
		  -- accepted tasks whose issue the mirror does not show yet: creation queued, in flight, or
		  -- delivered but not mirrored (a dead creation never counts; once mirrored, the issue
		  -- itself decides, open or closed)
		  select n.repo, coalesce((o.result->>'number')::int, 0), n.request_id::text, n.task->>'title', n.task->>'goal'
		    from intake n join outbox o on o.idem_key = n.creation_key
		   where n.repo = any($1) and n.request_id <> $4::uuid and o.state not in ('dead', 'held')
		     and ($5 = '' or not (exists (select 1 from requests q where q.request_id = n.request_id and q.agent = '`+SplitAgent+`')
		                          and `+canonParent("n.task", "n.repo")+` = $5))
		     and o.deployment is not distinct from nullif(current_setting('coordinator.deployment', true), '')
		     and not exists (select 1 from issues i where i.repo = n.repo
		                      and i.number = coalesce(n.issue_number, (o.result->>'number')::int))
		)
		select repo, number, request, title, `+scoreSQL+`
		  from cand`, s.Repositories, task.Title, task.Goal, task.RequestID, parent, parentRepo, parentNumber)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		return c, r.Scan(&c.Repo, &c.Number, &c.Request, &c.Title, &c.Score)
	})
	if err != nil {
		return nil, err
	}
	want := normalTitle(task.Title)
	var out []candidate
	for _, c := range all {
		c.Same = c.Repo == task.Repository
		c.Exact = want != "" && normalTitle(c.Title) == want
		if c.Exact || c.Score >= s.dup().Floor {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b candidate) int {
		switch {
		case a.Exact && a.Same != (b.Exact && b.Same):
			if a.Exact && a.Same {
				return -1
			}
			return 1
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return strings.Compare(a.ref(), b.ref())
	})
	return out, nil
}

func (s *Service) dup() Duplicates {
	if s.Duplicates == (Duplicates{}) {
		return DefaultDuplicates
	}
	return s.Duplicates
}

// judgeDuplicates logs every score and says whether to refuse (with the reason) or to flag
// (with the candidate).
func (s *Service) judgeDuplicates(task Task, found []candidate) (refuse string, flag *candidate) {
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	for _, c := range found {
		log.Info("intake: duplicate score", "request", task.RequestID, "title", task.Title,
			"candidate", c.ref(), "candidate_title", c.Title, "score", c.Score, "exact_title", c.Exact)
	}
	if len(found) == 0 {
		return "", nil
	}
	top := found[0]
	switch {
	case top.Exact && top.Same:
		return fmt.Sprintf("duplicate: %s has the same title (%q)", top.ref(), top.Title), nil
	case top.Score >= s.dup().Refuse:
		return fmt.Sprintf("duplicate: %s is %.2f similar in title and goal (%q); the limit is %.2f", top.ref(), top.Score, top.Title, s.dup().Refuse), nil
	}
	for _, c := range found {
		if c.Exact || c.Score >= s.dup().Flag {
			return "", &c // the same title in another repository, or similar enough to ask
		}
	}
	return "", nil
}

// goalOf is the SQL that extracts the Goal section of an issue body written by the Task form
// (in the browser, or by intake): the text between "### Goal" and the next heading, trimmed.
// (PostgreSQL takes a whole pattern's greediness from its first quantifier, so the first one here
// is lazy; a Goal that is the last section is matched by the second pattern.)
func goalOf(body string) string {
	return `btrim(coalesce(substring(` + body + ` from '### Goal[[:space:]]*?\n(.*?)\n###'),
		substring(` + body + ` from '### Goal[[:space:]]*?\n(.*)$'), ''), E' \t\r\n')`
}

// scoreSQL is the similarity of a candidate's title and goal ($2, $3 are the new task's).
const scoreSQL = `similarity(title || ' ' || goal, $2 || ' ' || $3)::float8`
