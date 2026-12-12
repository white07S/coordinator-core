package budget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
)

// Watch tells the owner when a provider reaches a limit, and when it is under again: a
// leader part. The gate itself is Decide, inside claim_next; this only speaks.
type Watch struct {
	Store     *store.Store
	Policy    Policy
	Incidents *notify.Incidents
	Route     string        // the notifier's route for budget notices
	Interval  time.Duration // default one minute
	Log       *slog.Logger
}

// Run checks every Interval until ctx ends.
func (w *Watch) Run(ctx context.Context) error {
	if w.Store == nil || w.Incidents == nil || w.Route == "" {
		return errors.New("budget watch: store, incidents and route are required")
	}
	interval := w.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := w.Round(ctx); err != nil && ctx.Err() == nil {
			w.log().Warn("budget watch: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Round posts a notice for each provider at a limit, and ends those that are under again.
func (w *Watch) Round(ctx context.Context) error {
	var firing []notify.Notice
	providers := make([]string, 0, len(w.Policy.Providers))
	for p := range w.Policy.Providers {
		providers = append(providers, p)
	}
	slices.Sort(providers)
	now := time.Now()
	for _, p := range providers {
		var st State
		var newest time.Duration // the age of the provider's newest reading of any window; -1: none
		if err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
			if st, err = w.Policy.Evaluate(ctx, tx, p); err != nil {
				return err
			}
			var age *float64
			if err := tx.QueryRow(ctx, `select extract(epoch from now() - max(measured_at))::float8 from usage_readings
				 where not cleared and provider = $1`, p).Scan(&age); err != nil {
				return err
			}
			newest = -1
			if age != nil {
				newest = time.Duration(*age * float64(time.Second))
			}
			return nil
		}); err != nil {
			return err
		}
		if n, ok := w.notice(st); ok {
			firing = append(firing, n)
		}
		// No reading of any window for long: the writer is likely broken, and the gate lets
		// one session of the provider work at a time.
		after := w.Policy.Providers[p].WarnUnknownAfter
		if after > 0 && !st.Known && (newest < 0 || newest >= after) {
			_, why := w.Policy.Allows(State{Provider: p, Unknown: st.Unknown, Why: st.Why}, Routine)
			age := "ever"
			if newest >= 0 {
				age = short(newest)
			}
			firing = append(firing, notify.Notice{Incident: "budget-unknown-" + p, Route: w.Route, Severity: "warning",
				Title: fmt.Sprintf("No %s usage reading for %s: one %s session at a time", p, age, p),
				Body: why + ". The coordinator reads it from the usage folder (usage.dir); " +
					"until a fresh figure arrives it lets only one session of this provider work at a time."})
		}
	}
	return w.Incidents.Round(ctx, now, firing)
}

func (w *Watch) notice(st State) (notify.Notice, bool) {
	if !w.Policy.OverLimit(st, Routine) {
		return notify.Notice{}, false
	}
	l := w.Policy.Providers[st.Provider]
	n := notify.Notice{Incident: "budget-" + st.Provider, Route: w.Route, Severity: "warning",
		Title: fmt.Sprintf("%s at %.0f%% of its %s window: no routine claims", st.Provider, st.Used, st.Window),
		Body: fmt.Sprintf("The coordinator hands %s no routine work at or above %.0f%% (urgent work up to %.0f%%). "+
			"Running sessions finish; issues that prefer %s go to the other provider where their Prefers allows.",
			st.Provider, l.Routine, l.Urgent, st.Provider)}
	if w.Policy.OverLimit(st, Urgent) {
		n.Severity = "critical"
		n.Title = fmt.Sprintf("%s at %.0f%% of its %s window: no claims at all", st.Provider, st.Used, st.Window)
	}
	return n, true
}

func (w *Watch) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}
