package claims

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Within is what the dispatcher lets a claim_next of its own hand out: only issues in
// these repositories (those with a free place for the provider), and only one whose Touches
// overlap no open claim's in its repository, at work or in review. A session started by hand is not limited (nil).
type Within struct {
	Repos []string
}

// Touches reads the paths an issue says it touches: its Touches section, one path or crate
// folder per line or comma, list marks and backticks dropped. None (missing, empty or "_No
// response_") is the whole repository.
func Touches(body string) []string {
	// The section: the lines after the last "### Touches" heading, up to the next heading.
	var section []string
	in := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, " \t\r")
		switch {
		case line == "### Touches":
			section, in = nil, true
		case strings.HasPrefix(line, "### "):
			in = false
		case in:
			section = append(section, line)
		}
	}
	var out []string
	for _, line := range section {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<!--") { // the coordinator's own marker after the last section
			continue
		}
		for _, p := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			p = strings.Trim(strings.TrimLeft(p, "-*+"), "`")
			p = strings.TrimSuffix(strings.TrimLeft(strings.TrimPrefix(p, "./"), "/"), "/")
			switch strings.ToLower(p) {
			case "", "_no", "response_", "none", "n/a", "all", ".", "*":
				// "_No response_", or words for nothing or everything: the whole repository
				if strings.ToLower(p) == "all" || p == "." || p == "*" {
					return nil
				}
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

// Overlap says whether two issues' Touches may change the same files: one path is the other or
// lies under it (by whole path segments). None is the whole repository, which overlaps anything.
func Overlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, x := range a {
		for _, y := range b {
			if x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/") {
				return true
			}
		}
	}
	return false
}

// holdingSQL is the claims that hold their files in a repository ($1), but one ($2): those at
// work (working, one paused for urgent work only until its session is gone; or in a fix round)
// and, with $3, those waiting in review too. Against the urgent issue it was paused for ($4 is
// the issue asking) a paused claim holds nothing, even while its session is still ending.
const holdingSQL = `select c.id::text, c.issue, c.pull_number, coalesce(i.body, '') from claims c
	  left join issues i on i.repo = c.repo and i.number = c.issue
	 where lower(c.repo) = lower($1) and c.closed_at is null and c.id::text <> $2
	   and ((c.state = 'working' and (c.paused_at is null or (c.paused_for is distinct from $4 and exists (select 1 from sessions s
	          where s.id = c.session_id and s.gone_at is null))))
	        or c.fix_base_sha is not null
	        or ($3 and c.state = 'review'))
	 order by c.issue`

// Blocker is a claim whose files an issue would share.
type Blocker struct {
	Claim string
	Issue int
	Pull  *int // nil: no pull request yet
}

// Blockers is the claims of the repository whose Touches overlap the issue's (its body), but the
// excepted one (its own, when a held claim runs again). Claims at work always count; those waiting
// in review count with inReview: for work with no pull request yet, which would otherwise open one
// beside an unmerged one. A fix round passes false: two pull requests in review would wait for
// each other for good. issue is the number of the issue asking; 0: a claim already held.
func Blockers(ctx context.Context, tx pgx.Tx, repo, body, except string, inReview bool, issue int) ([]Blocker, error) {
	rows, err := tx.Query(ctx, holdingSQL, repo, except, inReview, issue)
	if err != nil {
		return nil, err
	}
	mine := Touches(body)
	var out []Blocker
	var b Blocker
	var theirs string
	_, err = pgx.ForEachRow(rows, []any{&b.Claim, &b.Issue, &b.Pull, &theirs}, func() error {
		if Overlap(mine, Touches(theirs)) {
			out = append(out, b)
		}
		return nil
	})
	return out, err
}

// clear says whether a new claim on the issue (its body, its number) would share files with no
// open claim.
func clear(ctx context.Context, tx pgx.Tx, repo, body string, issue int) (bool, error) {
	blockers, err := Blockers(ctx, tx, repo, body, "", true, issue)
	return len(blockers) == 0, err
}
