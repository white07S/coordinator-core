package dispatch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/notify"
)

// A head waits for its review while its checks are pending. GitHub can show a check as pending
// although it runs nothing for it any more: every unfinished run's check suite is completed.
// Nothing here would ever end that wait, so after stalledNoticeAfter the owner is told. The
// record is in memory: a restart starts the time again. It is told only while the last look at the
// pull request confirmed it: a look that failed, or found the head no longer due, says nothing
// about what GitHub is running, but keeps the time the head was first seen like this.
const stalledNoticeAfter = 30 * time.Minute

type stalledChecks struct {
	repo, head, names string
	issue, pull       int
	since             time.Time // when this head was first seen like this
	confirmed         bool      // the last look at the pull request found it so
}

// noteStalled records whether the head's checks only look pending.
func (d *Dispatcher) noteStalled(ctx context.Context, c reviewCand, head string, runs []github.CheckRun, now time.Time) error {
	var names []string
	if github.StateOf(runs) == github.ChecksPending {
		suites := map[int64]string{}
		for _, r := range runs {
			if r.Completed() {
				continue
			}
			id := r.CheckSuite.ID
			if _, read := suites[id]; !read && id != 0 {
				status, err := d.GitHub.CheckSuiteStatus(ctx, github.Repo(c.repo), id)
				if err != nil {
					return err // what was known stays
				}
				suites[id] = status
			}
			if suites[id] != "completed" { // something is still queued or running
				names = nil
				break
			}
			names = append(names, oneLine(r.Name, 120))
		}
	}
	if len(names) == 0 {
		delete(d.stalled, c.claim)
		return nil
	}
	since := now
	if was, ok := d.stalled[c.claim]; ok && was.head == head {
		since = was.since
	}
	if d.stalled == nil {
		d.stalled = map[string]stalledChecks{}
	}
	d.stalled[c.claim] = stalledChecks{repo: c.repo, issue: c.issue, pull: c.pull, head: head,
		names: strings.Join(names, ", "), since: since, confirmed: true}
	return nil
}

// doubtStalled withholds the claim's record until a look confirms it again.
func (d *Dispatcher) doubtStalled(claim string) {
	if s, ok := d.stalled[claim]; ok {
		s.confirmed = false
		d.stalled[claim] = s
	}
}

// keepStalled forgets the claims that no longer wait for a review.
func (d *Dispatcher) keepStalled(waiting []reviewCand) {
	keep := map[string]stalledChecks{}
	for _, c := range waiting {
		if s, ok := d.stalled[c.claim]; ok {
			keep[c.claim] = s
		}
	}
	d.stalled = keep
}

// stalledNotices is a notice for each head that has looked pending for stalledNoticeAfter.
func (d *Dispatcher) stalledNotices(now time.Time) []notify.Notice {
	var out []notify.Notice
	for _, s := range d.stalled {
		if !s.confirmed || now.Sub(s.since) < stalledNoticeAfter {
			continue
		}
		out = append(out, notify.Notice{
			Incident: fmt.Sprintf("checks-stalled-%s-%d", strings.ReplaceAll(s.repo, "/", "-"), s.issue),
			Route:    d.Route, Severity: "warning",
			Title: fmt.Sprintf("Checks of %s#%d (for #%d) look pending, but GitHub is running nothing", s.repo, s.pull, s.issue),
			Body: fmt.Sprintf("Commit %s: %s. The check suite is completed, yet the check is not, so the review of this "+
				"head does not start. Re-run the check on GitHub.", short(s.head), s.names)})
	}
	return out
}
