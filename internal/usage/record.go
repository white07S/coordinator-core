package usage

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

// Keep is how long readings are kept: long enough for a week's window and the status page.
const Keep = 30 * 24 * time.Hour

// Recorder copies the Source's readings into usage_readings, one row per new measurement.
// It runs in the leader's epoch.
type Recorder struct {
	Store    *store.Store
	Source   Source
	Interval time.Duration // default one minute
	Log      *slog.Logger
}

// Run records every Interval until ctx ends. A failed round is logged; the next one tries again.
func (r *Recorder) Run(ctx context.Context) error {
	if r.Store == nil || r.Source == nil {
		return errors.New("usage recorder: store and source are required")
	}
	interval := r.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := r.Record(ctx); err != nil && ctx.Err() == nil {
			r.log().Warn("usage: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Record stores each reading whose measurement is newer than the last one stored for its
// provider and window, clears missing providers and drops readings older than Keep.
func (r *Recorder) Record(ctx context.Context) error {
	batch, err := r.Source.Readings(ctx)
	if err != nil {
		return err
	}
	return r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		for _, provider := range batch.Missing {
			if _, err := tx.Exec(ctx, `update usage_readings set cleared = true
				where provider = $1 and not cleared`, provider); err != nil {
				return err
			}
		}
		for _, x := range batch.Readings {
			var resets *time.Time
			if !x.ResetsAt.IsZero() {
				resets = &x.ResetsAt
			}
			if _, err := tx.Exec(ctx, `
				insert into usage_readings (provider, window_name, window_minutes, used_percent, resets_at, measured_at)
				select $1, $2, $3, $4, $5, $6
				 where not exists (select 1 from usage_readings
				                    where provider = $1 and window_name = $2 and measured_at >= $6)
				on conflict (provider, window_name, measured_at) do nothing`,
				x.Provider, x.Window, x.Minutes, x.UsedPercent, resets, x.MeasuredAt); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `delete from usage_readings where measured_at < now() - make_interval(secs => $1)`, Keep.Seconds())
		return err
	})
}

func (r *Recorder) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// Latest is each window's last stored reading for a provider, with its age as of the database's
// clock (now(): the transaction's start, so call it in a short one). A window without a row is
// absent from the map: unknown. An age may be slightly negative: a measurement up to five
// minutes ahead of this clock is accepted.
func Latest(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, provider string) (map[string]Stored, error) {
	rows, err := q.Query(ctx, `
		select distinct on (window_name) window_name, window_minutes, used_percent::float8, resets_at, measured_at,
		       extract(epoch from now() - measured_at)::float8
		  from usage_readings where not cleared and provider = $1
		 order by window_name, measured_at desc`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Stored{}
	for rows.Next() {
		var s Stored
		var minutes *int32
		var resets *time.Time
		var age float64
		if err := rows.Scan(&s.Window, &minutes, &s.UsedPercent, &resets, &s.MeasuredAt, &age); err != nil {
			return nil, err
		}
		if minutes != nil {
			s.Minutes = int(*minutes)
		}
		if resets != nil {
			s.ResetsAt = *resets
		}
		s.Age = time.Duration(age * float64(time.Second))
		out[s.Window] = s
	}
	return out, rows.Err()
}

// Stored is a reading as kept, with its age.
type Stored struct {
	Window      string
	Minutes     int
	UsedPercent float64
	ResetsAt    time.Time
	MeasuredAt  time.Time
	Age         time.Duration
}
