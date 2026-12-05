package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/usage"
)

// Watch is a leader part: each round it stores the new checks, judges each provider's
// login and keeps the notices current: a warning from WarnBefore ahead of an expiry
// (auth-expiry-<provider>), a critical while a login does not work (auth-failed-<provider>), each
// ended when resolved. The gate (budget.Decide) reads the same judgement.
type Watch struct {
	Store     *store.Store
	Source    Source
	Policy    Policy
	Incidents *notify.Incidents // nil: checks are stored and judged, nothing is sent
	Route     string
	Interval  time.Duration // default one minute
	Log       *slog.Logger
}

// Run works every Interval until ctx ends.
func (w *Watch) Run(ctx context.Context) error {
	if w.Store == nil || w.Source == nil || (w.Incidents != nil && w.Route == "") {
		return errors.New("auth watch: store, source (and a route for notices) are required")
	}
	interval := w.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := w.Round(ctx); err != nil && ctx.Err() == nil {
			w.log().Warn("auth watch: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Round stores the checks the source has, judges every provider and posts the notices.
func (w *Watch) Round(ctx context.Context) error {
	checks, err := w.Source.Checks(ctx)
	if err != nil {
		// No checks to store: the judgement still runs on those stored, so an expiry is
		// still announced while the folder cannot be read.
		w.log().Warn("auth watch: no checks read", "err", err)
	} else if err := Record(ctx, w.Store, checks); err != nil {
		return err
	}
	var firing []notify.Notice
	for _, p := range usage.Providers {
		var st Status
		if err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
			st, err = w.Policy.Judge(ctx, tx, p)
			return err
		}); err != nil {
			return err
		}
		login := LoginCommand[p]
		// The expiry warning lasts from WarnBefore ahead until the login is renewed, past the
		// expiry too (then beside the failure), so it is never "ended" while nothing changed.
		if !st.ExpiresAt.IsZero() && time.Until(st.ExpiresAt) < w.Policy.WarnBefore {
			title := fmt.Sprintf("The %s login on the runner's machine expires in %s", p, inWords(time.Until(st.ExpiresAt)))
			if !st.ExpiresAt.After(time.Now()) {
				title = fmt.Sprintf("The %s login on the runner's machine has expired", p)
			}
			firing = append(firing, notify.Notice{Incident: "auth-expiry-" + p, Route: w.Route, Severity: "warning", Title: title,
				Body: fmt.Sprintf("It expires at %s. From then on the coordinator gives %s no new work. Only the owner can renew it: `%s` as the owner on the runner's machine.",
					st.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"), p, login)})
		}
		if st.Unchecked {
			firing = append(firing, notify.Notice{Incident: "auth-unchecked-" + p, Route: w.Route, Severity: "warning",
				Title: fmt.Sprintf("The %s login on the runner's machine is not being checked", p),
				Body: unchecked(st) + ". The check runs outside the coordinator, as the owner (auth/" + p + ".json in the usage folder); " +
					"until it runs again a renewal, an expiry or a failed login goes unnoticed."})
		}
		if st.Health == Failed {
			firing = append(firing, notify.Notice{Incident: "auth-failed-" + p, Route: w.Route, Severity: "critical",
				Title: fmt.Sprintf("The %s login on the runner's machine does not work", p),
				Body: st.Reason + ". The coordinator gives " + p + " no new work until it works again; running sessions are left alone. " +
					"Only the owner can log in again: `" + login + "` as the owner on the runner's machine."})
		}
	}
	if w.Incidents == nil {
		return nil
	}
	return w.Incidents.Round(ctx, time.Now(), firing)
}

// LoginCommand is how the owner logs each provider in again on the runner's machine.
var LoginCommand = map[string]string{"claude": "claude auth login", "codex": "codex login"}

// inWords writes a time ahead as "3 days" or "47 hours".
func inWords(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	if h := int(d.Hours()); h >= 2 {
		return fmt.Sprintf("%d hours", h)
	}
	return fmt.Sprintf("%d minutes", max(int(d.Minutes()), 0))
}

func (w *Watch) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// unchecked says since when a provider's login has not been checked.
func unchecked(st Status) string {
	if st.CheckedAt.IsZero() {
		return st.Provider + ": no login check yet"
	}
	return fmt.Sprintf("%s: the last login check was %s ago", st.Provider, time.Since(st.CheckedAt).Round(time.Minute))
}
