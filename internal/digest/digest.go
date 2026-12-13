// Package digest sends the owner a daily summary through the
// notifier, on its configured route: what was done, what is blocked, what is stale, and the
// spend per provider and model. It is a leader part; a day's digest is sent once (the `digests`
// row is written after the notifier took it, under the lease).
package digest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
)

// Digest is the leader part.
type Digest struct {
	Store    *store.Store
	Lease    *leader.Lease
	Notifier notify.Notifier
	Route    string        // the notifier's route, e.g. daily
	At       time.Duration // the time of day (UTC) from which the day's digest is due
	Board    string        // the board key of board_items, for the Status of blocked issues
	Log      *slog.Logger
	Now      func() time.Time
}

func (d *Digest) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// Run checks every minute until ctx ends.
func (d *Digest) Run(ctx context.Context) error {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := d.Round(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, leader.ErrNotLeader) {
			d.log().Warn("digest: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Round sends today's digest if it is due and not sent yet. Sent reports whether it did.
func (d *Digest) Round(ctx context.Context) error {
	now := d.now()
	day := now.Truncate(24 * time.Hour)
	if now.Before(day.Add(d.At)) {
		return nil
	}
	var sent bool
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select exists (select 1 from digests where day = $1)`, day).Scan(&sent)
	}); err != nil || sent {
		return err
	}
	var s Summary
	if err := d.Store.InTx(ctx, pgx.RepeatableRead, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		s, err = Read(ctx, tx, d.Board, 24*time.Hour)
		return err
	}); err != nil {
		return err
	}
	// Sent before it is recorded: a crash in between sends it twice (Alertmanager keeps one
	// incident while it is active), never not at all.
	if err := d.Notifier.Notify(ctx, notify.Notice{Incident: "daily-digest", Route: d.Route, Severity: "info",
		Title: "Coordinator: the day in brief (" + day.Format("2006-01-02") + ")", Body: s.Text(), Until: now.Add(time.Hour)}); err != nil {
		return err
	}
	return d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := d.Lease.Guard(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into digests (day) values ($1) on conflict do nothing`, day); err != nil {
			return err
		}
		// The counts the next digest's spend starts from.
		_, err := tx.Exec(ctx, `insert into digest_tokens (claim_id, tokens)
			select id, tokens from claims where tokens is not null
			on conflict (claim_id) do update set tokens = excluded.tokens, at = now()`)
		return err
	})
}

func (d *Digest) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// Item is one issue in a list.
type Item struct {
	Repo  string
	Issue int
	Title string
	Note  string
}

// Spend is what one provider's model counted in the period.
type Spend struct {
	Provider, Model string
	Tokens          int64
	Claims          int
}

// Usage is a plan window's latest reading.
type Usage struct {
	Provider, Window string
	Used             float64
}

// Summary is the digest's content.
type Summary struct {
	Done, Blocked, Stale []Item
	Spend                []Spend
	Usage                []Usage
}

// Read gathers the summary of the last period.
func Read(ctx context.Context, tx pgx.Tx, board string, period time.Duration) (Summary, error) {
	var s Summary
	items := func(sql string, args ...any) ([]Item, error) {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) {
			var it Item
			return it, r.Scan(&it.Repo, &it.Issue, &it.Title, &it.Note)
		})
	}
	secs := period.Seconds()
	var err error
	// Done: claims merged in the period.
	if s.Done, err = items(`select c.repo, c.issue, coalesce(i.title, ''), c.agent
		  from claims c left join issues i on i.repo = c.repo and i.number = c.issue
		 where c.close_reason = 'merged' and c.closed_at > now() - make_interval(secs => $1)
		 order by c.closed_at`, secs); err != nil {
		return s, err
	}
	// Blocked: open issues labelled blocked.
	if s.Blocked, err = items(`select i.repo, i.number, i.title, coalesce(b.fields->'Status'->>'Name', '')
		  from issues i left join board_items b on b.board = $1 and b.repo = i.repo and b.number = i.number
		 where i.state = 'open' and not i.is_pr and 'blocked' = any(i.labels)
		 order by i.repo, i.number`, board); err != nil {
		return s, err
	}
	// Stale: each open claim at most once, with nothing for a day, or its dispatcher session idle
	// for an hour.
	if s.Stale, err = items(`
		select c.repo, c.issue, coalesce(i.title, ''), c.agent || ': ' || case
		         when c.last_activity_at < now() - interval '24 hours' then
		           c.state || ', nothing since ' || to_char(c.last_activity_at at time zone 'UTC', 'YYYY-MM-DD HH24:MI') || ' UTC'
		         else 'session idle since ' || to_char(s.activity_at at time zone 'UTC', 'YYYY-MM-DD HH24:MI') || ' UTC' end
		  from claims c left join issues i on i.repo = c.repo and i.number = c.issue
		  left join sessions s on s.id = c.session_id
		 where c.closed_at is null
		   and (c.last_activity_at < now() - interval '24 hours'
		        or (s.started_by = 'dispatcher' and s.gone_at is null and s.activity in ('idle', 'waiting')
		            and s.activity_at < now() - interval '1 hour'))
		 order by 1, 2`); err != nil {
		return s, err
	}
	// Spend: the tokens counted since the last digest (each claim's count then, digest_tokens), by
	// provider and the model of the claim's session ("by hand" for sessions not the dispatcher's).
	rows, err := tx.Query(ctx, `select a.provider, coalesce(nullif(s.model, ''), case when s.started_by = 'dispatcher' then 'default' else 'by hand' end),
		       sum(c.tokens - coalesce(dt.tokens, 0))::bigint, count(*)::int
		  from claims c join agents a on a.name = c.agent left join sessions s on s.id = c.session_id
		  left join digest_tokens dt on dt.claim_id = c.id
		 where c.tokens > coalesce(dt.tokens, 0)
		 group by 1, 2 order by 1, 2`)
	if err != nil {
		return s, err
	}
	if s.Spend, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Spend, error) {
		var x Spend
		return x, r.Scan(&x.Provider, &x.Model, &x.Tokens, &x.Claims)
	}); err != nil {
		return s, err
	}
	// Plan usage: the latest reading of each window measured in the last six hours (an older one
	// is no figure to report).
	rows, err = tx.Query(ctx, `select distinct on (provider, window_name) provider, window_name, used_percent::float8
		  from usage_readings where not cleared and measured_at > now() - interval '6 hours'
		 order by provider, window_name, measured_at desc`)
	if err != nil {
		return s, err
	}
	s.Usage, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Usage, error) {
		var u Usage
		return u, r.Scan(&u.Provider, &u.Window, &u.Used)
	})
	return s, err
}

// Text writes the summary for the notice's body (plain text with a few lines per part, shown as
// written by a chat channel the notifier delivers to).
func (s Summary) Text() string {
	var b strings.Builder
	list := func(title string, items []Item, empty string) {
		fmt.Fprintf(&b, "%s (%d)\n", title, len(items))
		if len(items) == 0 {
			fmt.Fprintf(&b, "  %s\n", empty)
		}
		for i, it := range items {
			if i == 8 {
				fmt.Fprintf(&b, "  … and %d more\n", len(items)-8)
				break
			}
			fmt.Fprintf(&b, "  %s#%d %s", it.Repo, it.Issue, clip(it.Title, 60))
			if it.Note != "" {
				fmt.Fprintf(&b, " — %s", it.Note)
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	// Spend and usage first: a body cut for length loses the end of the lists, not the numbers.
	b.WriteString("Spend since the last digest (tokens counted for each claim, by provider and model)\n")
	if len(s.Spend) == 0 {
		b.WriteString("  none\n")
	}
	for _, x := range s.Spend {
		fmt.Fprintf(&b, "  %s %s: %s tokens over %d claim(s)\n", x.Provider, x.Model, millions(x.Tokens), x.Claims)
	}
	sort.SliceStable(s.Usage, func(i, j int) bool { return s.Usage[i].Provider < s.Usage[j].Provider })
	b.WriteString("Plan usage now:")
	if len(s.Usage) == 0 {
		b.WriteString(" no reading in the last six hours")
	}
	for _, u := range s.Usage {
		fmt.Fprintf(&b, " %s %s %.0f%%;", u.Provider, u.Window, u.Used)
	}
	b.WriteString("\n\n")
	list("Done (merged)", s.Done, "nothing merged")
	list("Blocked", s.Blocked, "nothing blocked")
	list("Stale", s.Stale, "nothing stale")
	out := strings.TrimSpace(b.String())
	if r := []rune(out); len(r) > maxBody { // a chat message often takes at most 4096
		out = string(r[:maxBody-20]) + "\n… (cut for length)"
	}
	return out
}

// maxBody keeps the notice within what a chat channel shows.
const maxBody = 3800

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func millions(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}
