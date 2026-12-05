package claims

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Within is what the dispatcher lets a claim_next of its own hand out: only issues in
// these repositories (those with a free place for the provider), and only one whose Touches
// overlap no running claim's in its repository. A session started by hand is not limited (nil).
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

// running is the Touches of each claim at work in the repository but the one excepted: working
// (one paused for urgent work only until its session is gone: then it waits, and the urgent issue
// goes first) or in a fix round.
func running(ctx context.Context, tx pgx.Tx, repo, except string) ([][]string, error) {
	rows, err := tx.Query(ctx, runningSQL, repo, except)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, Touches(body))
	}
	return out, rows.Err()
}

// runningSQL is the claims at work in a repository ($1) but one ($2): their id and issue body.
const runningSQL = `select c.id::text, coalesce(i.body, '') from claims c left join issues i on i.repo = c.repo and i.number = c.issue
	 where lower(c.repo) = lower($1) and c.closed_at is null and c.id::text <> $2
	   and ((c.state = 'working' and (c.paused_at is null or exists (select 1 from sessions s
	          where s.id = c.session_id and s.gone_at is null)))
	        or c.fix_base_sha is not null)`

// Blockers is the claims at work in the repository whose Touches overlap the issue's (its body).
func Blockers(ctx context.Context, tx pgx.Tx, repo, body string) ([]string, error) {
	rows, err := tx.Query(ctx, runningSQL, repo, "")
	if err != nil {
		return nil, err
	}
	type at struct{ id, body string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (at, error) {
		var x at
		return x, r.Scan(&x.id, &x.body)
	})
	if err != nil {
		return nil, err
	}
	mine := Touches(body)
	var out []string
	for _, x := range list {
		if Overlap(mine, Touches(x.body)) {
			out = append(out, x.id)
		}
	}
	return out, nil
}

// clear says whether the issue's Touches overlap no running claim's in its repository.
func clear(ctx context.Context, tx pgx.Tx, repo, body string) (bool, error) {
	return Clear(ctx, tx, repo, body, "")
}

// Clear says whether an issue's Touches (its body) overlap no claim at work in the repository but
// the excepted one (its own, when a held claim resumes: a fix round, paused work).
func Clear(ctx context.Context, tx pgx.Tx, repo, body, except string) (bool, error) {
	busy, err := running(ctx, tx, repo, except)
	if err != nil {
		return false, err
	}
	mine := Touches(body)
	for _, t := range busy {
		if Overlap(mine, t) {
			return false, nil
		}
	}
	return true, nil
}
