package dispatch

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/prflow"
)

const requestLabel = "changes-requested"

// labelsWorld is a claim in review whose fix round has ended and whose changes-requested label
// is off. The issue is mirrored from a fake GitHub by the poller, and the dispatcher reads the
// label's history from the same fake, so a label edit goes the whole way: the maintainer's
// account and the workers' account each edit through their own token.
type labelsWorld struct {
	*world
	f                *fake.GitHub
	maintainer, bot  *github.Client
	reader           *github.Client
	claim, issue     string
	number           int
	branch           string
	poll             func()
	requested        func() bool
	lastRequestEvent func() time.Time
}

// labelReads is the world's GitHub stub, except that the label history comes from the fake.
type labelReads struct {
	GitHubReads
	client *github.Client
}

func (r labelReads) LastLabelChange(ctx context.Context, repo github.Repo, n int, label string) (time.Time, error) {
	return r.client.LastLabelChange(ctx, repo, n, label)
}

func newLabelsWorld(t *testing.T) *labelsWorld {
	t.Helper()
	w := newWorld(t)
	const number = 22
	w.issue(number, "S", "")
	sid, a := w.started()
	cid, _, _ := w.claimOf(sid)
	w.exec(`update claims set state = 'review', lease_until = null, pull_number = 9, changes_requested = false,
		fix_pushed_at = now() - interval '1 hour' where id = $1::uuid`, cid)
	w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: sid, Alive: false}}})
	w.exec(`update dispatches set done_at = now() - interval '10 minutes'`)
	w.pulls.heads[a.Payload.Branch] = "aaa"

	f := fake.New()
	t.Cleanup(f.Close)
	f.AddRepo(w.repo)
	for f.AddIssue(w.repo, "x") < number {
	}
	f.AddProject("PVT_t", w.svc.Board.Login, 1, map[string][]string{"Status": {"Todo", "In Progress", "In Review", "Done"}})
	client := func(token string) *github.Client {
		return github.New(token, github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond, Worker: workerLogin})
	}
	l := &labelsWorld{world: w, f: f, maintainer: client("maintainer"), bot: client(workerLogin), reader: client("coordinator"),
		claim: cid, number: number, branch: a.Payload.Branch}
	w.d.GitHub = labelReads{GitHubReads: w.pulls, client: l.reader}
	p := &poller.Poller{Store: w.s, GitHub: l.reader, Leader: w.d.Lease, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config: poller.Config{Repositories: []github.Repo{github.Repo(w.repo)}, BoardLogin: w.svc.Board.Login, BoardNumber: 1, WorkerLogin: workerLogin}}
	prflow.Register(p, w.svc)
	l.poll = func() {
		t.Helper()
		if err := p.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	l.requested = func() bool {
		var requested bool
		w.one(`select changes_requested from claims where id = $1::uuid`, []any{&requested}, cid)
		return requested
	}
	l.lastRequestEvent = func() time.Time {
		last, err := l.reader.LastLabelChange(context.Background(), github.Repo(w.repo), number, requestLabel)
		if err != nil {
			t.Fatal(err)
		}
		return last
	}
	t.Cleanup(func() {
		for _, q := range []string{`delete from issues where repo = $1`, `delete from cursors where repo = $1`, `delete from pull_requests where repo = $1`,
			`delete from dependencies where repo = $1`, `delete from issue_state where repo = $1`} {
			w.exec(q, w.repo)
		}
		w.exec(`delete from board_items where board = $1`, w.svc.BoardKey())
	})
	return l
}

func (l *labelsWorld) add(c *github.Client) {
	l.t.Helper()
	if _, _, err := c.AddLabels(context.Background(), github.Repo(l.repo), l.number, []string{requestLabel}); err != nil {
		l.t.Fatal(err)
	}
	l.poll()
}

func (l *labelsWorld) remove(c *github.Client) {
	l.t.Helper()
	if _, err := c.RemoveLabel(context.Background(), github.Repo(l.repo), l.number, requestLabel); err != nil {
		l.t.Fatal(err)
	}
	l.poll()
}

// fixStarts runs a dispatch round and gives the fix sessions it queued for the claim.
func (l *labelsWorld) fixStarts() []Action {
	l.t.Helper()
	l.round()
	return l.workStarts(l.sync(SyncRequest{}))
}

func (l *labelsWorld) wantRound(t *testing.T) {
	t.Helper()
	starts := l.fixStarts()
	if len(starts) != 1 || !strings.Contains(starts[0].Payload.Prompt, "the owner asked for changes") || starts[0].Payload.Branch != l.branch {
		t.Fatalf("no round for the maintainer's request: %+v", starts)
	}
	var queued int
	l.one(`select count(*) from dispatches where payload->>'claim_id' = $1 and kind = 'start' and done_at is null`, []any{&queued}, l.claim)
	if queued != 1 || !l.requested() {
		t.Fatalf("queued starts %d, requested %v", queued, l.requested())
	}
}

func (l *labelsWorld) wantNoRound(t *testing.T) {
	t.Helper()
	if starts := l.fixStarts(); len(starts) != 0 {
		t.Fatalf("a round started: %+v", starts)
	}
}

// Only the maintainer's changes-requested label starts a review's next round; the workers'
// account putting it back starts nothing, asks for nothing and moves nothing the round is
// authorised by.
func TestReviewRestartByLabelActor(t *testing.T) {
	t.Run("maintainer puts the label back", func(t *testing.T) {
		l := newLabelsWorld(t)
		l.poll()
		l.wantNoRound(t)
		l.add(l.maintainer)
		if !l.requested() || l.lastRequestEvent().IsZero() {
			t.Fatalf("requested %v, last change %v", l.requested(), l.lastRequestEvent())
		}
		l.wantRound(t)
	})
	t.Run("workers account puts the label back", func(t *testing.T) {
		l := newLabelsWorld(t)
		l.poll()
		before := l.lastRequestEvent()
		l.add(l.bot)
		if l.requested() || !l.lastRequestEvent().Equal(before) {
			t.Fatalf("requested %v, last change %v, was %v", l.requested(), l.lastRequestEvent(), before)
		}
		l.wantNoRound(t)
		// Not through the mirror either: even with the flag set, the history does not authorise.
		l.exec(`update claims set changes_requested = true where id = $1::uuid`, l.claim)
		l.wantNoRound(t)
		if !l.lastRequestEvent().Equal(before) {
			t.Fatalf("last change moved to %v", l.lastRequestEvent())
		}
	})
	t.Run("maintainer takes a requested label off", func(t *testing.T) {
		l := newLabelsWorld(t)
		l.poll()
		l.add(l.maintainer)
		if !l.requested() {
			t.Fatal("not requested")
		}
		l.remove(l.maintainer)
		if l.requested() {
			t.Fatal("still requested")
		}
		l.wantNoRound(t)
	})
	t.Run("workers account takes a requested label off", func(t *testing.T) {
		l := newLabelsWorld(t)
		l.poll()
		l.add(l.maintainer)
		asked := l.lastRequestEvent()
		l.remove(l.bot)
		if !l.requested() || !l.lastRequestEvent().Equal(asked) {
			t.Fatalf("requested %v, last change %v, was %v", l.requested(), l.lastRequestEvent(), asked)
		}
		l.wantRound(t)
	})
}
