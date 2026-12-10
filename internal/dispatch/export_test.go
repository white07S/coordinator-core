package dispatch

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
)

// RunnerWorld is a world for a test that drives the real runner, which is outside this package.
type RunnerWorld struct {
	API    *API
	Repo   string
	Issue  func(n int, urgent bool)
	Round  func()
	Paused func() bool // the claim on issue n = 40 is paused
	Held   func() int  // the claims holding files against routine work
}

// NewRunnerWorld is newWorld with one worker place.
func NewRunnerWorld(t *testing.T) RunnerWorld {
	w := newWorld(t)
	return RunnerWorld{API: w.api, Repo: w.repo, Round: w.round,
		Issue: func(n int, urgent bool) {
			w.issue(n, "S", "")
			if urgent {
				w.exec(`update issues set labels = '{urgent}' where repo = $1 and number = $2`, w.repo, n)
			}
		},
		Paused: func() (paused bool) {
			w.one(`select paused_at is not null from claims where repo = $1 and issue = 40`, []any{&paused}, w.repo)
			return paused
		},
		Held: func() (n int) {
			t.Helper()
			if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				blockers, err := claims.Blockers(ctx, tx, w.repo, "", "", true, 0)
				n = len(blockers)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return n
		},
	}
}
