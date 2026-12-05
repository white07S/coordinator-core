// Package auth watches the providers' logins on the runner's machine (DESIGN §8): a problem is seen before it
// stops work. The checks are made outside the coordinator, as the owner (timers of the
// deployment), and published in auth/<provider>.json of the usage
// folder. Source is the boundary; Dir the one implementation. Nothing secret is read: the files
// hold a state, an expiry and an error class, never an e-mail, an organisation or a token.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/usage"
)

// Check is one look at a provider's login.
type Check struct {
	Provider  string
	CheckedAt time.Time
	LoggedIn  *bool     // nil: the check could not tell
	ExpiresAt time.Time // zero: the provider gives no expiry
	Works     *bool     // an authenticated call succeeded; nil: none was made (Claude: none exists)
	Error     string
}

// Source gives each provider's latest check it has.
type Source interface {
	Checks(ctx context.Context) ([]Check, error)
}

// Dir reads <Path>/auth/<provider>.json.
type Dir struct {
	Path string
	Log  *slog.Logger
	Now  func() time.Time // tests
}

type file struct {
	SchemaVersion int     `json:"schema_version"`
	Tool          string  `json:"tool"`
	CheckedAt     int64   `json:"checked_at"`
	LoggedIn      *bool   `json:"logged_in"`
	ExpiresAt     *int64  `json:"expires_at"`
	Works         *bool   `json:"works"`
	Error         *string `json:"error"`
}

// Checks reads each provider's file; a missing one is no check, a bad one is logged and skipped.
func (d Dir) Checks(context.Context) ([]Check, error) {
	if _, err := os.Stat(d.Path); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	var out []Check
	for _, p := range usage.Providers {
		c, err := d.read(p, now)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				d.log().Warn("auth: check ignored", "provider", p, "err", err)
			}
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (d Dir) read(provider string, now time.Time) (Check, error) {
	b, err := os.ReadFile(filepath.Join(d.Path, "auth", provider+".json"))
	if err != nil {
		return Check{}, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return Check{}, err
	}
	switch {
	case f.SchemaVersion != 1:
		return Check{}, fmt.Errorf("schema_version %d is not 1", f.SchemaVersion)
	case f.Tool != provider:
		return Check{}, fmt.Errorf("tool %q in auth/%s.json", f.Tool, provider)
	case f.CheckedAt <= 0:
		return Check{}, errors.New("no checked_at")
	case time.Unix(f.CheckedAt, 0).After(now.Add(5 * time.Minute)):
		return Check{}, errors.New("checked_at is in the future")
	}
	c := Check{Provider: provider, CheckedAt: time.Unix(f.CheckedAt, 0), LoggedIn: f.LoggedIn, Works: f.Works}
	if f.ExpiresAt != nil && *f.ExpiresAt > 0 {
		c.ExpiresAt = time.Unix(*f.ExpiresAt, 0)
	}
	if f.Error != nil {
		c.Error = *f.Error
		if len(c.Error) > 200 {
			c.Error = c.Error[:200]
		}
	}
	return c, nil
}

func (d Dir) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// Record stores each check not stored yet, and drops checks older than usage.Keep.
func Record(ctx context.Context, s *store.Store, checks []Check) error {
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		for _, c := range checks {
			var expires *time.Time
			if !c.ExpiresAt.IsZero() {
				expires = &c.ExpiresAt
			}
			var errText *string
			if c.Error != "" {
				errText = &c.Error
			}
			if _, err := tx.Exec(ctx, `insert into auth_checks (provider, checked_at, logged_in, expires_at, works, error)
				values ($1, $2, $3, $4, $5, $6) on conflict (provider, checked_at) do nothing`,
				c.Provider, c.CheckedAt, c.LoggedIn, expires, c.Works, errText); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `delete from auth_checks where checked_at < now() - make_interval(secs => $1)`, usage.Keep.Seconds())
		return err
	})
}

// Health is a login's state as the coordinator judges it.
type Health int

const (
	Unknown  Health = iota // no recent check: nothing is held back for it
	OK                     // logged in, not near its expiry
	Expiring               // works, but expires within WarnBefore: the owner renews it
	Failed                 // logged out, refused or expired: the provider gets no new work
)

func (h Health) String() string {
	return [...]string{"unknown", "ok", "expiring", "failed"}[h]
}

// Policy is how far ahead an expiry is announced and how old a check may be.
type Policy struct {
	WarnBefore time.Duration // e.g. 5 days
	StaleAfter time.Duration // e.g. 45 minutes, for checks that run every few minutes
}

// Status is a provider's login health and why.
type Status struct {
	Provider  string
	Health    Health
	Reason    string
	ExpiresAt time.Time // the newest expiry any check reported; zero: none
	CheckedAt time.Time
	// Unchecked: unknown because there is no check or the last is stale (the checker has
	// stopped), as against a check that could not tell.
	Unchecked bool
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Judge reads the provider's checks and judges the login, by the database's clock (checks dated
// more than five minutes ahead of it are ignored):
//   - failed when its expiry has passed: the newest expiry any check reported, kept through
//     checks that could not tell, however old;
//   - failed when the last two checks, both younger than StaleAfter, each say it does not work:
//     logged out, or logged in with its authenticated call refused. A check that could not tell
//     (no status, the tool would not start) is no evidence either way, and one bad check alone
//     (a timeout) is not a failed login;
//   - expiring when that expiry is within WarnBefore;
//   - unknown with no check, a stale one, or one that could not tell;
//   - ok otherwise.
func (p Policy) Judge(ctx context.Context, q querier, provider string) (Status, error) {
	rows, err := q.Query(ctx, `select checked_at, logged_in, expires_at, works, coalesce(error, ''),
		       extract(epoch from now() - checked_at)::float8, now(),
		       (select x.expires_at from auth_checks x
		         where x.provider = $1 and x.expires_at is not null and x.checked_at <= now() + interval '5 minutes'
		         order by x.checked_at desc limit 1)
		  from auth_checks where provider = $1 and checked_at <= now() + interval '5 minutes'
		 order by checked_at desc limit 2`, provider)
	if err != nil {
		return Status{}, err
	}
	type row struct {
		Check
		age    float64
		now    time.Time
		expiry *time.Time
	}
	var last []row
	for rows.Next() {
		var r row
		var expires *time.Time
		if err := rows.Scan(&r.CheckedAt, &r.LoggedIn, &expires, &r.Works, &r.Error, &r.age, &r.now, &r.expiry); err != nil {
			rows.Close()
			return Status{}, err
		}
		if expires != nil {
			r.ExpiresAt = *expires
		}
		last = append(last, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Status{}, err
	}
	st := Status{Provider: provider, Health: Unknown, Reason: provider + ": no login check yet", Unchecked: true}
	if len(last) == 0 {
		return st, nil
	}
	c := last[0]
	// Whatever the health, a checker that stopped is news.
	st.CheckedAt, st.Unchecked = c.CheckedAt, !fresh0(c.age, p.StaleAfter)
	if c.expiry != nil {
		st.ExpiresAt = *c.expiry
	}
	fresh := func(r row) bool { return fresh0(r.age, p.StaleAfter) }
	// notWorking is a check's own evidence that the login does not work.
	notWorking := func(r row) (bool, string) {
		switch {
		case r.LoggedIn != nil && !*r.LoggedIn:
			return true, "logged out"
		// Refused: the server answered with an error. A timeout or a closed pipe is no answer.
		case r.LoggedIn != nil && *r.LoggedIn && r.Works != nil && !*r.Works && strings.HasPrefix(r.Error, "RuntimeError"):
			return true, "its authenticated call is refused (" + r.Error + ")"
		}
		return false, ""
	}
	bad, why := notWorking(c)
	twice := bad && fresh(c) && len(last) == 2 && fresh(last[1])
	if twice {
		twice, _ = notWorking(last[1])
	}
	switch {
	case !st.ExpiresAt.IsZero() && !st.ExpiresAt.After(c.now):
		st.Health, st.Reason = Failed, fmt.Sprintf("%s: the login expired at %s", provider, st.ExpiresAt.UTC().Format(time.RFC3339))
	case twice:
		st.Health, st.Reason = Failed, provider+": "+why+", twice running"
	case !st.ExpiresAt.IsZero() && st.ExpiresAt.Before(c.now.Add(p.WarnBefore)):
		st.Health, st.Reason = Expiring, fmt.Sprintf("%s: the login expires at %s", provider, st.ExpiresAt.UTC().Format(time.RFC3339))
	case !fresh(c):
		st.Reason = fmt.Sprintf("%s: the last login check was %s ago", provider, time.Duration(c.age*float64(time.Second)).Round(time.Minute))
	case c.LoggedIn == nil:
		st.Reason = fmt.Sprintf("%s: the login check could not tell (%s)", provider, c.Error)
	case bad:
		st.Reason = provider + ": " + why + ", once (a second check decides)"
	default:
		st.Health, st.Reason = OK, ""
	}
	return st, nil
}

func fresh0(age float64, staleAfter time.Duration) bool {
	return time.Duration(age*float64(time.Second)) <= staleAfter
}
