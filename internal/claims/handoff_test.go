package claims

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// A worker's commit that changes .github/workflows is handed to a maintainer: the claim goes to
// review with no lease and no pull request, keeping the commit, and the issue is told. A maintainer's
// pull request from the branch is then paired with it, as a worker's own would be.
func TestHandoff(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	c := w.claim(a).Claim
	ctx := context.Background()
	if err := w.svc.Handoff(ctx, a, c.ID, c.Fence, uuid(), sha, []string{"src/x.go", ".github/workflows/ci.yml"}); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and state = 'review' and lease_until is null
		and handoff_sha = $2 and handoff_at is not null and pull_number is null and closed_at is null`, c.ID, sha); n != 1 {
		t.Fatal("the claim is not waiting for a maintainer's push")
	}
	if n := w.count(`select count(*) from outbox where kind = 'comment' and order_key like $1 || '#%'
		and payload::text like '%a maintainer pushes it%'`, w.repo); n != 1 {
		t.Fatalf("%d comments on the issue", n)
	}
	// Its fence no longer works: the claim is out of the worker's hands; a second hand-off says so.
	if _, err := w.svc.Heartbeat(ctx, a, c.ID, c.Fence); !errors.Is(err, ErrReleased) {
		t.Fatalf("heartbeat after the hand-off: %v", err)
	}
	if err := w.svc.Handoff(ctx, a, c.ID, c.Fence, uuid(), sha, []string{".github/workflows/ci.yml"}); !errors.Is(err, ErrHandoff) ||
		!strings.Contains(err.Error(), "handed off already") {
		t.Fatalf("a second hand-off: %v", err)
	}
	if n := w.count(`select count(*) from outbox where kind = 'board_field' and order_key like $1 || '#%'
		and payload->'args'->>'option_name' = 'In Review'`, w.repo); n != 1 {
		t.Fatalf("%d In Review writes", n)
	}
	// A maintainer's pull request from the branch.
	if err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return w.svc.OpenPull(ctx, tx, Pull{Repo: w.repo, Issue: 1, Number: 40, Branch: c.Branch, HeadRepo: w.repo, Cause: "t"})
	}); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and state = 'review' and pull_number = 40`, c.ID); n != 1 {
		t.Fatal("a maintainer's pull request is not the claim's")
	}
	// A second pull request does not take it over.
	if err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return w.svc.OpenPull(ctx, tx, Pull{Repo: w.repo, Issue: 1, Number: 41, Branch: c.Branch, HeadRepo: w.repo, Cause: "u"})
	}); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and pull_number = 40`, c.ID); n != 1 {
		t.Fatal("taken over by a second pull request")
	}
}

// Refused: a commit that changes no workflow (the worker pushes it), a stale fence, a short sha.
// The claim stays working.
func TestHandoffRefused(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	c := w.claim(a).Claim
	ctx := context.Background()
	for _, x := range []struct {
		fence int64
		sha   string
		files []string
		want  error
	}{
		{c.Fence, sha, []string{"src/x.go", "docs/.github/workflows/x.yml", ".github/dependabot.yml"}, ErrHandoff},
		{c.Fence, sha, nil, ErrHandoff},
		{c.Fence, "0123456", []string{".github/workflows/ci.yml"}, ErrHandoff},
		{c.Fence + 1, sha, []string{".github/workflows/ci.yml"}, ErrReleased},
	} {
		err := w.svc.Handoff(ctx, a, c.ID, x.fence, uuid(), x.sha, x.files)
		if !errors.Is(err, x.want) {
			t.Errorf("%v: %v, want %v", x.files, err, x.want)
		}
	}
	// A pull request from the branch already open: refused, naming it.
	w.exec(`insert into pull_requests (repo, number, state, head_ref, body, updated_at) values ($1, 7, 'open', $2, '', now())`, w.repo, c.Branch)
	t.Cleanup(func() { w.exec(`delete from pull_requests where repo = $1`, w.repo) })
	if err := w.svc.Handoff(ctx, a, c.ID, c.Fence, uuid(), sha, []string{".github/workflows/ci.yml"}); !errors.Is(err, ErrHandoff) ||
		!strings.Contains(err.Error(), "#7") {
		t.Fatalf("with a pull request open: %v", err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and state = 'working' and handoff_at is null`, c.ID); n != 1 {
		t.Fatal("a refused hand-off changed the claim")
	}
	if !strings.HasPrefix(Workflows, ".github/") || !TouchesWorkflows([]string{"./.github/workflows/a.yml"}) {
		t.Fatal("TouchesWorkflows")
	}
}
