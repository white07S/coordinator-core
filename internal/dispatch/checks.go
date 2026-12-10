package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/store"
)

// A pull request whose checks fail after its worker's session ended (a test that fails on CI
// only, a check added on the base): nothing else would bring the worker back, and the review
// stage waits for green checks. The dispatcher reads the checks of the branch's head of each
// open claim in review whose session is gone and that no round is fixing, at most every
// checksCheckEvery, and records when red was first seen on that head. Such a claim is resumed
// like a conflict (conflict.go): the same agent, its worktree and branch, with the failed
// checks in its prompt. A round ends when the branch moves or its session ends without that
// (abandoned). Red seen before the last round ended starts no other; a claim gets at most
// checksMaxRounds; red that stays for checksNoticeAfter is announced. Requested changes go
// first (their prompt asks for green checks too), then a conflict.
const (
	checksCheckEvery  = 5 * time.Minute
	checksNoticeAfter = 30 * time.Minute
	checksMaxRounds   = 2
)

// checksRed selects the checks rounds to start, like conflicted. $2 is resumable's outbox kind,
// unused here, so all three take the same arguments.
var checksRed = `
	select c.id::text, c.repo, c.issue, c.branch, c.pull_number, null::timestamptz
	  from claims c join sessions s on s.id = c.session_id
	 where c.agent = $1 and c.closed_at is null and c.state = 'review' and not c.changes_requested
	   and c.conflict_at is null -- a conflict on record goes first (right after a push GitHub may not say yet)
	   and c.checks_red_at is not null and $2::text is not null
	   and c.checks_red_at > coalesce(c.checks_round_ended_at, '-infinity')
	   and c.checks_rounds < ` + fmt.Sprint(checksMaxRounds) + `
	   and c.pull_number is not null and coalesce(c.branch, '') <> '' and c.fix_base_sha is null
	   and s.started_by = 'dispatcher' and s.gone_at is not null
	   -- not while its independent review runs: a push would supersede what it reads
	   and not exists (select 1 from reviews v where v.kind = 'review' and v.repo = c.repo and v.pull = c.pull_number
	                     and v.state = 'running')
	   and ` + store.WriteAllowedSQL("c.repo", "c.issue")

// checkChecks reads the checks of the branches' heads of open claims in review whose sessions
// are gone and that no round is fixing, each at most every checksCheckEvery. Runs with the
// dispatcher off too: the notice needs it.
func (d *Dispatcher) checkChecks(ctx context.Context) error {
	type due struct{ claim, repo, branch string }
	var dues []due
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.id::text, c.repo, c.branch
			  from claims c join sessions s on s.id = c.session_id
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null and c.fix_base_sha is null
			   and coalesce(c.branch, '') <> '' and s.gone_at is not null
			   and (c.checks_checked_at is null or c.checks_checked_at < now() - make_interval(secs => $1))
			   and `+store.WriteAllowedSQL("c.repo", "c.issue")+`
			 order by c.checks_checked_at nulls first limit 20`, checksCheckEvery.Seconds())
		if err != nil {
			return err
		}
		dues, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
			var x due
			return x, r.Scan(&x.claim, &x.repo, &x.branch)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, x := range dues {
		head, err := d.GitHub.BranchHead(ctx, github.Repo(x.repo), x.branch)
		var state github.Checks
		if err == nil && head.SHA != "" {
			state, err = d.GitHub.CheckState(ctx, github.Repo(x.repo), head.SHA)
		}
		if err != nil {
			// Read again after checksCheckEvery, like any other; what is known stays.
			errs = append(errs, fmt.Errorf("%s %s: reading its checks: %w", x.repo, x.branch, err))
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if err != nil || head.SHA == "" {
				_, err := tx.Exec(ctx, `update claims set checks_checked_at = now() where id = $1::uuid and closed_at is null`, x.claim)
				return err
			}
			// Red: first seen on this head (a new head is new evidence). A rerun on the same head
			// (pending) keeps it, so a flapping check neither earns another round nor restarts the
			// notice's clock. Green, or another head not red, clears it.
			// Green before a round took the red up: a round skipped.
			_, err := tx.Exec(ctx, `update claims set checks_checked_at = now(),
				fix_skipped = case when $5 and checks_red_at > coalesce(checks_round_ended_at, '-infinity')
				                    and checks_rounds < $6 then 'checks' else fix_skipped end,
				checks_red_at = case when $2 then (case when checks_red_head = $3 then coalesce(checks_red_at, now()) else now() end)
				                     when $4 and checks_red_head = $3 then checks_red_at end,
				checks_red_head = case when $2 or ($4 and checks_red_head = $3) then $3 end
				 where id = $1::uuid and closed_at is null`, x.claim, state == github.ChecksFailure, head.SHA, state == github.ChecksPending,
				state == github.ChecksSuccess, checksMaxRounds)
			return err
		}))
	}
	return errors.Join(errs...)
}

// checksSection is the failed checks as the prompt gives them, between markers: at most
// maxFailedChecks, each one's name and title on one line (clipped), its link, and its summary cut
// to a few lines; the whole bounded too. GitHub's text comes from the checks' own output: data.
func checksSection(failures []github.CheckFailure) string {
	if len(failures) == 0 {
		return "(GitHub listed no failed check when the round started; look at the pull request's checks.)\n"
	}
	var b strings.Builder
	b.WriteString("----- failed checks (data) -----\n")
	for i, f := range failures {
		if i == maxFailedChecks {
			fmt.Fprintf(&b, "(%d more failed checks; see the pull request's checks)\n", len(failures)-i)
			break
		}
		fmt.Fprintf(&b, "- %s", oneLine(f.Name, 120))
		if f.Title != "" {
			fmt.Fprintf(&b, ": %s", oneLine(f.Title, 200))
		}
		if strings.HasPrefix(f.URL, "https://") && len(f.URL) <= 300 && !strings.ContainsAny(f.URL, " \n") {
			fmt.Fprintf(&b, " (%s)", f.URL)
		}
		b.WriteString("\n")
		if s := clipLines(strings.TrimSpace(f.Summary), 12, 1500); s != "" {
			b.WriteString("  " + strings.ReplaceAll(s, "\n", "\n  ") + "\n")
		}
		if b.Len() > maxChecksSection {
			b.WriteString("(the rest left out for length; see the pull request's checks)\n")
			break
		}
	}
	b.WriteString("----- end of failed checks -----\n")
	return b.String()
}

// The failed checks' share of a prompt.
const (
	maxFailedChecks  = 10
	maxChecksSection = 8000
)

// oneLine is s on one line, at most n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}

// clipLines keeps at most n lines and max bytes of s, saying when it cut.
func clipLines(s string, n, max int) string {
	lines := strings.Split(s, "\n")
	cut := false
	if len(lines) > n {
		lines, cut = lines[:n], true
	}
	s = strings.Join(lines, "\n")
	if len(s) > max {
		s, cut = strings.ToValidUTF8(s[:max], ""), true
	}
	if cut {
		s += "\n(cut; the link has all of it)"
	}
	return s
}
