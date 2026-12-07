// Package budget decides whether a provider may start work, from its plan usage (DESIGN
// §8). The figures are the provider's own (usage_readings), so
// the owner's use counts too. A window that is missing or stale is unknown, never spare.
package budget

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/usage"
)

// Class is the kind of work asking for budget.
type Class int

const (
	Routine       Class = iota // an issue in Todo
	Urgent                     // an issue labelled `urgent`
	Orchestration              // the coordinator's own model use (later milestones)
)

// Limits are one provider's thresholds, in percent of each window it must report.
type Limits struct {
	Windows []string // the windows that must be known, e.g. ["5h", "weekly"]
	Routine float64  // no routine work at or above it
	Urgent  float64  // no work at all at or above it
	// The coordinator's own model use: a warning at Warn, none at or above Stop (zero: none).
	OrchestrationWarn, OrchestrationStop float64
	// WarnUnknownAfter: a notice when no window of the provider has had a reading for this
	// long (its writer is likely broken). Zero: none. Claude's figures come only while a
	// session runs, so its quiet nights are no fault; a provider read on a schedule is.
	WarnUnknownAfter time.Duration
}

// Policy is every provider's limits and how old a reading may be. With Logins, a provider whose
// login has failed gets no new work either.
type Policy struct {
	StaleAfter time.Duration
	Providers  map[string]Limits
	Logins     *auth.Policy
}

// Check says what is wrong with the policy, if anything. A policy without providers is refused:
// leaving the budget out of the configuration is how it is turned off.
func (p Policy) Check() error {
	var errs []error
	if p.StaleAfter <= 0 {
		errs = append(errs, errors.New("stale_after is required"))
	}
	if len(p.Providers) == 0 {
		errs = append(errs, errors.New("providers is required"))
	}
	for name, l := range p.Providers {
		if !slices.Contains(usage.Providers, name) {
			errs = append(errs, fmt.Errorf("%s: not a provider (%s)", name, strings.Join(usage.Providers, ", ")))
		}
		if len(l.Windows) == 0 {
			errs = append(errs, fmt.Errorf("%s: windows is required", name))
		}
		for _, w := range l.Windows {
			known := false
			for _, n := range usage.Windows {
				known = known || n == w
			}
			if !known {
				errs = append(errs, fmt.Errorf("%s: window %q is not 5h or weekly", name, w))
			}
		}
		if l.WarnUnknownAfter < 0 {
			errs = append(errs, fmt.Errorf("%s: warn_unknown_after must not be negative", name))
		}
		if !(0 < l.Routine && l.Routine <= l.Urgent && l.Urgent <= 100) {
			errs = append(errs, fmt.Errorf("%s: 0 < routine ≤ urgent ≤ 100", name))
		}
		if l.OrchestrationStop != 0 && !(l.Routine <= l.OrchestrationWarn && l.OrchestrationWarn <= l.OrchestrationStop && l.OrchestrationStop <= 100) {
			errs = append(errs, fmt.Errorf("%s: routine ≤ orchestration warn ≤ stop ≤ 100", name))
		}
	}
	return errors.Join(errs...)
}

// State is a provider's usage as the budget sees it: known when every window it must report has
// a reading younger than StaleAfter whose window has not reset since. Used is the highest of the
// windows that are known, even when another is not: a known figure over a limit always counts.
type State struct {
	Provider string
	Known    bool
	Used     float64 // the highest known window's share
	Window   string  // that window ("" when none is known)
	Unknown  []string
	Why      []string // per unknown window: why
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Evaluate reads the provider's latest readings. A provider without limits is known at 0.
func (p Policy) Evaluate(ctx context.Context, q querier, provider string) (State, error) {
	st := State{Provider: provider, Known: true}
	l, ok := p.Providers[provider]
	if !ok {
		return st, nil
	}
	latest, err := usage.Latest(ctx, q, provider)
	if err != nil {
		return State{}, err
	}
	for _, w := range l.Windows {
		r, ok := latest[w]
		why := ""
		switch {
		case !ok:
			why = "no reading"
		case r.Age > p.StaleAfter:
			why = "last reading " + short(r.Age) + " old"
		case !r.ResetsAt.IsZero() && r.ResetsAt.Before(r.MeasuredAt.Add(r.Age)):
			why = "reset since its last reading"
		}
		if why != "" {
			st.Unknown, st.Why = append(st.Unknown, w), append(st.Why, w+": "+why)
			continue
		}
		if r.UsedPercent >= st.Used {
			st.Used, st.Window = r.UsedPercent, w
		}
	}
	st.Known = len(st.Unknown) == 0
	return st, nil
}

// short writes a duration as "30m", "2h5m".
func short(d time.Duration) string {
	s := d.Round(time.Minute).String()
	s = strings.TrimSuffix(s, "0s")
	if s == "" {
		return "0m"
	}
	return s
}

// Allows says whether work of the class may start at this state, and why not. A known window
// at or over the limit refuses whatever the others say; otherwise an unknown window refuses (the
// gate then lets one session start, Decide).
func (p Policy) Allows(st State, c Class) (bool, string) {
	l, ok := p.Providers[st.Provider]
	if !ok {
		return true, ""
	}
	limit, name := l.Routine, "routine"
	switch c {
	case Urgent:
		limit, name = l.Urgent, "urgent"
	case Orchestration:
		limit, name = l.OrchestrationStop, "orchestration"
	}
	if st.Window != "" && st.Used >= limit {
		return false, fmt.Sprintf("budget: %s at %.0f%% of its %s window (%s limit %.0f%%)", st.Provider, st.Used, st.Window, name, limit)
	}
	if !st.Known {
		return false, fmt.Sprintf("budget: %s usage unknown (%s)", st.Provider, strings.Join(st.Why, "; "))
	}
	return true, ""
}

// OverLimit says whether a known window is at or over the class's limit: no unknown window
// can make work possible then.
func (p Policy) OverLimit(st State, c Class) bool {
	ok, _ := p.Allows(State{Provider: st.Provider, Known: true, Used: st.Used, Window: st.Window}, c)
	return !ok
}

// Decision is what claim_next may hand out to one provider's session now.
type Decision struct {
	Routine, Urgent bool
	Reason          string // why not, when either is false
	// PrefersElsewhere names the other provider while it may still take routine work: issues
	// that prefer it are left to it (Prefers is honoured while it has budget).
	PrefersElsewhere string
}

// Decide is the gate, inside claim_next's transaction. It locks the provider's row, so that
// decisions for one provider are taken one at a time (DESIGN §2): with an unknown reading only
// one session of the provider may work at a time, and two concurrent claims cannot both be it.
func (p Policy) Decide(ctx context.Context, tx pgx.Tx, provider string) (Decision, error) {
	if _, ok := p.Providers[provider]; ok {
		if _, err := tx.Exec(ctx, `select 1 from providers where name = $1 for update`, provider); err != nil {
			return Decision{}, err
		}
	}
	return p.Peek(ctx, tx, provider)
}

// Peek is Decide without the lock: what the gate would say now, for a reader that hands out
// nothing (the status page's read-only transaction).
func (p Policy) Peek(ctx context.Context, tx pgx.Tx, provider string) (Decision, error) {
	d := Decision{Routine: true, Urgent: true}
	if _, ok := p.Providers[provider]; !ok {
		return d, nil // another kind of agent: no budget of ours to keep
	}
	if failed, why, err := p.loginFailed(ctx, tx, provider); err != nil || failed {
		return Decision{Reason: why}, err
	}
	st, err := p.Evaluate(ctx, tx, provider)
	if err != nil {
		return Decision{}, err
	}
	n, err := Working(ctx, tx, provider)
	if err != nil {
		return Decision{}, err
	}
	d = p.Verdict(st, n)
	for other := range p.Providers {
		if other == provider {
			continue
		}
		ost, err := p.Evaluate(ctx, tx, other)
		if err != nil {
			return Decision{}, err
		}
		// Unknown still lets the other provider take one session: its preference stands, unless
		// a known window of it is already at its routine limit, or its login has failed.
		failed, _, err := p.loginFailed(ctx, tx, other)
		if err != nil {
			return Decision{}, err
		}
		if !failed && !p.OverLimit(ost, Routine) {
			d.PrefersElsewhere = other
		}
	}
	return d, nil
}

// Working counts the provider's sessions at work: working claims (one paused for urgent work,
// only until its session is gone), and claims in review with a fix under way.
func Working(ctx context.Context, q querier, provider string) (int, error) {
	rows, err := q.Query(ctx, `select count(*) from claims c join agents a on a.name = c.agent
		 where a.provider = $1 and c.closed_at is null
		   and ((c.state = 'working' and (c.paused_at is null or exists (select 1 from sessions s
		          where s.id = c.session_id and s.gone_at is null)))
		        or (c.state = 'review' and c.fix_base_sha is not null))`, provider)
	if err != nil {
		return 0, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowTo[int])
}

// Verdict is the gate's rule on a provider's state with `working` sessions at work (Decide
// takes the lock, the login and the preference around it; the status page shows it as is):
// with an unknown reading only one session at a time, and the known windows decide the rest.
func (p Policy) Verdict(st State, working int) Decision {
	provider := st.Provider
	d := Decision{Routine: true, Urgent: true}
	if !st.Known && !p.OverLimit(st, Routine) {
		if working > 0 {
			_, why := p.Allows(st, Routine)
			d = Decision{Reason: fmt.Sprintf("%s; one %s session at a time until a fresh reading, and %d is working", why, provider, working)}
		}
		return d
	}
	// Known, or a known window already at the routine limit: the limits decide (unknown
	// windows cannot make more work possible, and the one-session allowance is only for
	// a provider with no figure against it).
	known := State{Provider: provider, Known: true, Used: st.Used, Window: st.Window}
	var why string
	d.Routine, why = p.Allows(known, Routine)
	d.Urgent, d.Reason = p.Allows(known, Urgent)
	if d.Reason == "" {
		d.Reason = why
	}
	// Urgent work still possible while a window is unknown (it may be past urgent): one
	// session at a time, as for routine work with no figure against it.
	if !st.Known && d.Urgent && working > 0 {
		_, unknown := p.Allows(State{Provider: provider, Unknown: st.Unknown, Why: st.Why}, Urgent)
		d.Urgent = false
		d.Reason = fmt.Sprintf("%s; and %s: one %s session at a time until a fresh reading, and %d is working", why, unknown, provider, working)
	}
	return d
}

// loginFailed says whether the provider's login is judged failed: no new work then. An
// unknown login holds nothing back.
func (p Policy) loginFailed(ctx context.Context, tx pgx.Tx, provider string) (bool, string, error) {
	if p.Logins == nil {
		return false, "", nil
	}
	st, err := p.Logins.Judge(ctx, tx, provider)
	if err != nil || st.Health != auth.Failed {
		return false, "", err
	}
	return true, "login: " + st.Reason + "; no new work for " + provider + " until it works again", nil
}
