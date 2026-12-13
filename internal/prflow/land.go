package prflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// A repository's landing policies.
const (
	LandOff         = "off"
	LandMerge       = "merge"
	LandFastForward = "fast-forward"
)

// Rule is how a repository's pull requests are landed. Name and Email are who must have authored
// and committed every commit of a fast-forward.
type Rule struct {
	Method      string
	Name, Email string
}

// Lander lands a worker's pull request once the merge gate passes (DESIGN §9 "Landing"). Round,
// on the leader, decides and records the intent in the outbox; Deliver, called by the outbox,
// checks again and acts. Whatever it does not land is left for a human, with a notice.
type Lander struct {
	Store       *store.Store
	Lease       *leader.Lease
	GitHub      *github.Client
	Rules       map[string]Rule // by lower-case owner/name; a repository not here is off
	WorkerLogin string          // only this user's pull requests are landed
	Public      func(repo string) bool
	Dispatcher  bool              // coordinator.dispatcher.enabled: said in a merge-of-base request
	Incidents   *notify.Incidents // nil: no notices
	Route       string
	Interval    time.Duration // default 1 minute
	WaitNotice  time.Duration // default 1 hour: how long checks, a review or a fix may take before it is told
	Log         *slog.Logger

	seen map[string]unlanded // why each pull request was not landed, last round
}

// unlanded is why a pull request is not landed. Waiting: it may pass by itself (checks, a review
// or a fix under way). Since is when it was first found waiting.
type unlanded struct {
	why     string
	waiting bool
	since   time.Time
}

func (l *Lander) rule(repo string) Rule { return l.Rules[strings.ToLower(repo)] }

// Run does a round every Interval until ctx ends.
func (l *Lander) Run(ctx context.Context) error {
	interval := l.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := l.Round(ctx); err != nil && ctx.Err() == nil && l.Log != nil {
			l.Log.Warn("land: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

type candidate struct {
	repo        string
	issue, pull int
	fixing      bool // in a fix round: its head is about to move
}

// Round looks at every claim's pull request in review in a repository that lands: it records the
// intent to land those the gate passes, and keeps a notice for those left for a human. A reason
// is told once two rounds in a row found it, so a state that is only passing is not; one that is
// waiting is told once it has lasted WaitNotice.
func (l *Lander) Round(ctx context.Context) error {
	var list []candidate
	if err := l.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select repo, issue, pull_number, fix_base_sha is not null from claims
			where closed_at is null and state = 'review' and pull_number is not null order by repo, pull_number`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
			var c candidate
			return c, r.Scan(&c.repo, &c.issue, &c.pull, &c.fixing)
		})
		return err
	}); err != nil {
		return err
	}
	seen := map[string]unlanded{}
	var firing []notify.Notice
	var errs []error
	wait := l.WaitNotice
	if wait <= 0 {
		wait = time.Hour
	}
	for _, c := range list {
		if m := l.rule(c.repo).Method; m != LandMerge && m != LandFastForward {
			continue
		}
		key := fmt.Sprintf("%s#%d", c.repo, c.pull)
		before, found := l.seen[key]
		u, err := l.consider(ctx, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			u = before // not known this round: as before
		}
		if u.why == "" {
			continue
		}
		u.since = time.Now()
		if found && u.waiting && before.waiting {
			u.since = before.since
		}
		seen[key] = u
		if u.waiting && time.Since(u.since) < wait || !u.waiting && before.why != u.why {
			continue
		}
		firing = append(firing, notify.Notice{Incident: fmt.Sprintf("land-%s-%d", strings.ReplaceAll(c.repo, "/", "-"), c.pull),
			Route: l.Route, Severity: "warning",
			Title: fmt.Sprintf("%s (for #%d) is not landed: it is left for you", key, c.issue),
			Body:  "Why: " + u.why})
	}
	l.seen = seen
	if l.Incidents != nil {
		errs = append(errs, l.Incidents.Round(ctx, time.Now(), firing))
	}
	return errors.Join(errs...)
}

// consider enqueues the landing of one pull request if it may land, and otherwise says why it is
// not landed (nothing while there is nothing to tell: not a worker's, or being landed).
func (l *Lander) consider(ctx context.Context, c candidate) (unlanded, error) {
	var none unlanded
	repo := github.Repo(c.repo)
	pr, err := l.GitHub.GetPull(ctx, repo, c.pull)
	if err != nil {
		return none, err
	}
	if pr.State != "open" || pr.MergedAt != nil || l.WorkerLogin == "" || !strings.EqualFold(pr.User.Login, l.WorkerLogin) ||
		!strings.EqualFold(pr.Head.Repo.FullName, c.repo) {
		return none, nil
	}
	if c.fixing {
		return unlanded{why: "a fix round is under way", waiting: true}, nil
	}
	head := pr.Head.SHA
	checks, err := reviews.Gate(ctx, l.Store, l.GitHub, c.repo, c.pull)
	if err != nil {
		return none, err
	}
	// The gate reads the pull request itself: had the head moved meanwhile, next round.
	if now, err := l.GitHub.GetPull(ctx, repo, c.pull); err != nil || now.Head.SHA != head {
		return none, err
	}
	if !reviews.Passed(checks) {
		ci, err := l.GitHub.CheckState(ctx, repo, head)
		if err != nil {
			return none, err
		}
		var reviewing bool
		if err := l.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select exists (select 1 from reviews where repo = $1 and pull = $2 and head_sha = $3
				and state in ('waiting', 'running'))`, c.repo, c.pull, head).Scan(&reviewing)
		}); err != nil {
			return none, err
		}
		return unlanded{why: "the merge gate fails: " + failed(checks), waiting: ci == github.ChecksPending || reviewing}, nil
	}

	method := l.rule(c.repo).Method
	needsMerge := false
	if method == LandFastForward {
		comparison, err := l.GitHub.Compare(ctx, repo, pr.Base.Ref, head)
		if err != nil {
			return none, err
		}
		needsMerge = NeedsBaseMerge(comparison)
	}
	var why string
	waiting := false
	err = l.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		why = ""
		if err := l.Lease.Guard(ctx, tx); err != nil {
			return err
		}
		var err error
		if why, err = retargeted(ctx, tx, c.repo, c.pull, head, pr.Base.Ref); err != nil || why != "" {
			return err
		}
		if needsMerge {
			attempted, err := RequestBaseMerge(ctx, tx, l.Dispatcher, c.repo, c.pull, head, pr.Base.Ref)
			if err != nil {
				return err
			}
			why = "the head does not contain " + pr.Base.Ref + ": waiting for a merge-of-base round"
			waiting = !attempted
			if attempted {
				why = "the merge-of-base round ended without an updated head"
			}
			return nil
		}
		// The intents recorded for this head so far; the latest decides.
		prefix := fmt.Sprintf("land:%s#%d:%s:%s:", c.repo, c.pull, head, method)
		var n int
		var state, lastError string
		var result []byte
		err = tx.QueryRow(ctx, `select count(*) over (), state, coalesce(last_error, ''), result from outbox
			where starts_with(idem_key, $1) order by id desc limit 1`, prefix).Scan(&n, &state, &lastError, &result)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if n > 0 {
			var o outcome
			if result != nil {
				if err := json.Unmarshal(result, &o); err != nil {
					return err
				}
			}
			switch {
			case state == "dead" || state == "held":
				why = lastError
				return nil
			case state != "done" || o.Landed:
				return nil
			case !o.Again:
				why = o.Reason
				return nil
			}
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: c.repo, Issue: c.pull, Key: fmt.Sprintf("%s%d", prefix, n),
			Payload: outbox.Land{Method: method, Head: head, Base: pr.Base.Ref, Evidence: l.evidence(c.repo, checks)}})
	})
	return unlanded{why: why, waiting: waiting}, err
}

// NeedsBaseMerge says whether the comparison of a base and a head calls for a
// merge-of-base round: only when the two diverged. A base that already contains
// the head ("behind", "identical") would only fast-forward the branch.
func NeedsBaseMerge(c github.Comparison) bool { return c.Status == "diverged" }

// RequestBaseMerge records one request per reviewed head, whether detected by
// the dispatcher or the landing gate. It reports whether a round already ran.
// enabled is coordinator.dispatcher.enabled: with the run-time switches it says
// whether the round can start now, which the comment tells.
func RequestBaseMerge(ctx context.Context, tx pgx.Tx, enabled bool, repo string, pull int, head, base string) (bool, error) {
	var attempted bool
	err := tx.QueryRow(ctx, `update claims set merge_requested_head = $3
		where repo = $1 and pull_number = $2 and closed_at is null and state = 'review'
		returning coalesce(merge_attempted_head = $3, false)`, repo, pull, head).Scan(&attempted)
	if err != nil {
		return false, err
	}
	running, err := dispatcherRuns(ctx, tx, enabled)
	if err != nil {
		return false, err
	}
	starts := ""
	if !running {
		starts = " The round starts when the dispatcher next runs."
	}
	return attempted, outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull,
		Key:     fmt.Sprintf("merge-base:%s#%d:%s", repo, pull, head),
		Payload: outbox.Comment{Body: fmt.Sprintf("The reviewed head `%s` is behind `%s`. A merge-of-base round is requested: merge the base into the branch without rebasing or force-pushing.%s Once CI passes, the merge is reviewed as a merge only.", head, base, starts)}})
}

// dispatcherRuns says whether the dispatcher starts worker sessions now.
func dispatcherRuns(ctx context.Context, tx pgx.Tx, enabled bool) (bool, error) {
	if !enabled {
		return false, nil
	}
	hold, err := switches.Read(ctx, tx, switches.DeployHold)
	if err != nil || hold.On {
		return false, err
	}
	st, err := switches.Read(ctx, tx, switches.Dispatcher)
	return st.On, err
}

// retargeted is why a pull request that passes the gate is still not the coordinator's to land:
// its base is not the one reviewed against.
func retargeted(ctx context.Context, tx pgx.Tx, repo string, pull int, head, base string) (string, error) {
	var reviewed string
	if err := tx.QueryRow(ctx, `select coalesce((select base_ref from reviews where kind = 'review' and repo = $1 and pull = $2
		and head_sha = $3 and state = 'posted' order by created_at desc limit 1), '')`, repo, pull, head).Scan(&reviewed); err != nil {
		return "", err
	}
	if reviewed != base {
		return fmt.Sprintf("it was reviewed against %q and now targets %q", reviewed, base), nil
	}
	return "", nil
}

func failed(checks []reviews.Check) string {
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.Name+" ("+c.Detail+")")
		}
	}
	return strings.Join(out, "; ")
}

// evidence is the gate's lines for the record. In a public repository only the conditions' names:
// their details say who reviewed, and in which session.
func (l *Lander) evidence(repo string, checks []reviews.Check) []string {
	public := l.Public != nil && l.Public(repo)
	out := make([]string, len(checks))
	for i, c := range checks {
		out[i] = "ok " + c.Name
		if !public {
			out[i] += ": " + c.Detail
		}
	}
	return out
}

// outcome is a delivered intent's result. Again: what stopped it may pass, so a later round may
// record a new intent for the same head.
type outcome struct {
	Landed bool   `json:"landed"`
	Commit string `json:"commit,omitempty"`
	Reason string `json:"reason,omitempty"`
	Again  bool   `json:"again,omitempty"`
}

// Deliver carries out one intent to land (outbox.Worker.Land). It looks at the base first, so a
// retry after an unknown outcome never lands twice. A landing GitHub refuses is an outcome, not a
// dead row: the pull request's later writes go on.
func (l *Lander) Deliver(ctx context.Context, repo github.Repo, pull int, a outbox.Land, key string, unknown bool) (any, error) {
	o, err := l.deliver(ctx, repo, pull, a, unknown)
	var api *github.Error
	var notSent *github.NotSentError
	if errors.As(err, &api) && api.Outcome == github.Refused && !errors.As(err, &notSent) {
		return outcome{Reason: "GitHub refused: " + api.Message}, nil
	}
	if err != nil {
		return nil, err
	}
	if o.Landed {
		body := fmt.Sprintf("Landed (%s): `%s` took `%s` as `%s`.\n\nThe merge gate:\n\n```\n%s\n```",
			a.Method, a.Base, a.Head, o.Commit, strings.Join(a.Evidence, "\n"))
		if err := l.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := l.Lease.Guard(ctx, tx); err != nil {
				return err
			}
			return outbox.Enqueue(ctx, tx, outbox.Write{Repo: string(repo), Issue: pull, Key: key + ":record",
				Payload: outbox.Comment{Body: body}})
		}); err != nil {
			return nil, err
		}
	}
	return o, nil
}

func (l *Lander) deliver(ctx context.Context, repo github.Repo, pull int, a outbox.Land, unknown bool) (outcome, error) {
	pr, err := l.GitHub.GetPull(ctx, repo, pull)
	if err != nil {
		return outcome{}, err
	}
	onBase, err := l.GitHub.Compare(ctx, repo, a.Base, a.Head)
	if err != nil {
		return outcome{}, err
	}
	if contained := onBase.Status == "behind" || onBase.Status == "identical"; contained || pr.MergedAt != nil {
		if !unknown {
			return outcome{Reason: "the base already has it, or it was merged by someone else"}, nil
		}
		commit := a.Head
		if a.Method == LandMerge && pr.MergeCommit != "" {
			commit = pr.MergeCommit
		}
		return outcome{Landed: true, Commit: commit}, nil
	}
	rule := l.rule(string(repo))
	switch {
	case rule.Method != a.Method:
		return outcome{Reason: "the repository's land setting changed"}, nil
	case pr.State != "open":
		return outcome{Reason: "the pull request is closed"}, nil
	}
	checks, err := reviews.Gate(ctx, l.Store, l.GitHub, string(repo), pull)
	if err != nil {
		return outcome{}, err
	}
	if !reviews.Passed(checks) {
		return outcome{Reason: "the merge gate fails: " + failed(checks), Again: true}, nil
	}
	if pr, err = l.GitHub.GetPull(ctx, repo, pull); err != nil {
		return outcome{}, err
	}
	if pr.Head.SHA != a.Head || pr.Base.Ref != a.Base {
		return outcome{Reason: "the head or the base changed after the gate passed", Again: true}, nil
	}
	var why string
	if err := l.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		why, err = retargeted(ctx, tx, string(repo), pull, a.Head, a.Base)
		return err
	}); err != nil || why != "" {
		return outcome{Reason: why, Again: true}, err
	}
	if a.Method == LandMerge {
		commit, err := l.GitHub.MergePull(ctx, repo, pull, a.Head)
		return outcome{Landed: err == nil, Commit: commit}, err
	}
	if onBase.Status != "ahead" {
		return outcome{Reason: fmt.Sprintf("the head does not contain %s: it cannot be fast-forwarded", a.Base), Again: true}, nil
	}
	if len(onBase.Commits) != onBase.Total {
		return outcome{Reason: fmt.Sprintf("only %d of its %d commits could be read", len(onBase.Commits), onBase.Total)}, nil
	}
	want := github.Signature{Name: rule.Name, Email: rule.Email}
	for _, c := range onBase.Commits {
		if c.Author != want || c.Committer != want {
			return outcome{Reason: fmt.Sprintf("commit %s is authored by %s <%s> and committed by %s <%s>, not %s <%s>",
				c.SHA, c.Author.Name, c.Author.Email, c.Committer.Name, c.Committer.Email, want.Name, want.Email)}, nil
		}
	}
	id, _, err := l.GitHub.RepoInfo(ctx, repo)
	if err != nil {
		return outcome{}, err
	}
	err = l.GitHub.FastForward(ctx, id, a.Base, pr.Head.Ref, a.Head)
	return outcome{Landed: err == nil, Commit: a.Head}, err
}
