package reconcile

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// world is the whole pipeline on one test's fake GitHub: the fake holds the truth; the poller
// mirrors it; claims decide; the outbox delivers; reconcile compares. Data is kept apart by
// repository, board and leader row on the shared coordinator_test.
type world struct {
	t       *testing.T
	s       *store.Store
	f       *fake.GitHub
	gh      *github.Client // the coordinator's client
	owner   *github.Client // the owner, editing in the "browser"
	workers *github.Client // the workers' account: its label edits do not count
	repo    string
	ids     board.IDs
	poller  *poller.Poller
	worker  *outbox.Worker
	claims  *claims.Service
	rec     *Reconciler
}

var statuses = []string{"Backlog", "Todo", "In Progress", "In Review", "Done"}

func newWorld(t *testing.T) *world {
	t.Helper()
	s := storetest.Open(t)
	name := storetest.Name(t)
	f := fake.New()
	t.Cleanup(f.Close)
	repo := "t/" + name
	f.AddRepo(repo)
	project := "PVT_" + name
	f.AddProject(project, name, 1, map[string][]string{"Status": statuses})
	opts := map[string]string{}
	for _, st := range statuses {
		opts[st] = fake.OptionID("Status", st)
	}
	ids := board.IDs{Login: name, Number: 1, ProjectID: project,
		Status: board.Field{ID: fake.FieldID("Status"), Options: opts}}

	ctx := context.Background()
	lname := storetest.Name(t)
	exec(t, s, `insert into leader (name) values ($1)`, lname)
	lease := leader.New(s, lname, 10*time.Minute) // outlasts a test; nothing renews it here
	if ok, err := lease.TryAcquire(ctx); !ok || err != nil {
		t.Fatalf("leader: %v %v", ok, err)
	}
	gh := github.New("t", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond, MinPause: 100 * time.Millisecond, Worker: "worker"})
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := &world{t: t, s: s, f: f, gh: gh, repo: repo, ids: ids,
		owner:   github.New("owner", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond}),
		workers: github.New("worker", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond})} // its token is its actor in the fake
	w.poller = &poller.Poller{Store: s, GitHub: gh, Leader: lease, Log: quiet,
		Config: poller.Config{Repositories: []github.Repo{github.Repo(repo)}, BoardLogin: name, BoardNumber: 1, WorkerLogin: "worker"}}
	w.worker = &outbox.Worker{Store: s, GitHub: gh, Leader: lease, Log: quiet, Settle: 50 * time.Millisecond,
		Idle: 5 * time.Millisecond, Scopes: []string{repo}}
	w.claims = &claims.Service{Store: s, Board: ids, Grace: time.Millisecond}
	w.rec = &Reconciler{Store: s, GitHub: gh, Leader: lease, Board: ids, Claims: w.claims, Log: quiet, Repos: []string{repo}}
	t.Cleanup(func() {
		for _, q := range []string{
			`delete from claims where repo = $1`, `delete from outbox where order_key like $1 || '#%'`,
			`delete from issue_state where repo = $1`, `delete from field_writes where repo = $1`,
			`delete from issues where repo = $1`, `delete from dependencies where repo = $1`,
			`delete from pull_requests where repo = $1`, `delete from cursors where repo = $1`,
			`delete from audit_log where repo = $1`,
		} {
			_ = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q, repo); return err })
		}
		_ = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `delete from board_items where board = $1`, name+"/1")
			return err
		})
	})
	return w
}

func exec(t *testing.T, s *store.Store, sql string, args ...any) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&n)
	}); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// agent makes an agent with a unique name.
func (w *world) agent() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := fmt.Sprintf("r-%x", b)
	exec(w.t, w.s, `insert into agents (name, provider, token_hash) values ($1, 'claude', $2)`, name, b)
	return name
}

// issue makes an issue on the fake, on the board, in Todo.
func (w *world) issue(title string) int {
	w.t.Helper()
	ctx := context.Background()
	n := w.f.AddIssue(w.repo, title)
	item, _, err := w.owner.AddToBoard(ctx, w.ids.ProjectID, w.f.Issue(w.repo, n).NodeID)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.owner.SetSingleSelect(ctx, w.ids.ProjectID, item, w.ids.Status.ID, w.ids.Status.Options["Todo"]); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *world) poll() {
	w.t.Helper()
	if err := w.poller.Poll(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) deliver() {
	w.t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		did, err := w.worker.DeliverOne(ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		if !did && w.count(`select count(*) from outbox where order_key like $1 || '#%' and state in ('pending','inflight')`, w.repo) == 0 {
			return
		}
		if !did {
			time.Sleep(10 * time.Millisecond)
		}
	}
	w.t.Fatal("the outbox did not drain")
}

func (w *world) round() {
	w.t.Helper()
	if err := w.rec.Round(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// claimDelivered claims an issue for agent and lets everything settle: delivered, mirrored.
func (w *world) claimDelivered(agent string) claims.Claim {
	w.t.Helper()
	w.poll()
	next, err := w.claims.ClaimNext(context.Background(), agent, "", newUUID())
	if err != nil || next.Claim == nil {
		w.t.Fatalf("claim: %+v %v", next, err)
	}
	w.deliver()
	w.poll()
	return *next.Claim
}

func (w *world) labels(n int) []string { return w.f.Issue(w.repo, n).Labels }

func (w *world) status(n int) string {
	return w.f.ItemValue(w.ids.ProjectID, w.f.Issue(w.repo, n).NodeID, "Status")
}

func (w *world) open(claimID string) bool {
	return w.count(`select count(*) from claims where id = $1::uuid and closed_at is null`, claimID) == 1
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// laterSecond waits until GitHub's clock (seconds) has moved past the last write: an edit made
// now is strictly later than it.
func laterSecond() { time.Sleep(1100 * time.Millisecond) }

// In step: a claimed issue whose label and Status are ours is left alone, round after round.
func TestInStepNothingHappens(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	writes := len(w.f.Effects())
	for range 3 {
		w.round()
		w.deliver()
	}
	if !w.open(c.ID) || len(w.f.Effects()) != writes {
		t.Fatalf("open %v, %d new writes", w.open(c.ID), len(w.f.Effects())-writes)
	}
	if !slices.Contains(w.labels(n), "owner:"+a) || w.status(n) != "In Progress" {
		t.Fatalf("labels %v, Status %q", w.labels(n), w.status(n))
	}
}

// The owner removes the agent's label in the browser: the claim is released, its session ended,
// and the label is not put back (DESIGN §1, rule 2).
func TestReconcileOwnerRemovesOwnerLabelReleases(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	if _, err := w.owner.RemoveLabel(context.Background(), github.Repo(w.repo), n, "owner:"+a); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if w.open(c.ID) {
		t.Fatal("the claim is still open after the owner took the label off")
	}
	if w.count(`select count(*) from sessions where id = $1::uuid and state = 'ended'`, c.SessionID) != 1 {
		t.Fatal("the session was not ended")
	}
	if slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatal("the label the owner removed was put back")
	}
	// Further rounds change nothing: no ping-pong.
	writes := len(w.f.Effects())
	w.poll()
	w.round()
	w.deliver()
	w.round()
	if got := len(w.f.Effects()) - writes; got != 0 {
		t.Fatalf("%d writes after the release settled", got)
	}
}

// The owner moves a claimed issue's Status back to Todo: released.
func TestReconcileOwnerMovesStatusReleases(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	items, _ := w.owner.BoardItems(context.Background(), w.ids.Login, 1)
	if _, err := w.owner.SetSingleSelect(context.Background(), w.ids.ProjectID, items[0].ItemID, w.ids.Status.ID, w.ids.Status.Options["Backlog"]); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if w.open(c.ID) {
		t.Fatal("the claim is still open after the owner moved its Status")
	}
	// The owner's values stand: Backlog stays, and the release gives nothing back on GitHub.
	for range 2 {
		w.poll()
		w.round()
		w.deliver()
	}
	if w.status(n) != "Backlog" || !slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatalf("Status %q, labels %v: the owner's edit was overwritten", w.status(n), w.labels(n))
	}
}

// The owner assigns a claimed issue to someone else (a second owner label): released, and the
// owner's label stands.
func TestReconcileOwnerReassignsReleases(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:me"}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if w.open(c.ID) {
		t.Fatal("the claim is still open after the owner assigned the issue to themselves")
	}
	if got := w.labels(n); !slices.Contains(got, "owner:me") || slices.Contains(got, "owner:"+a) {
		t.Fatalf("labels %v: want owner:me only", got)
	}
}

// The mirror is behind our write (lag): no release; after the settle time, the write is repaired
// (a new row), never taken for the owner's edit (rule 1).
func TestReconcileLagIsNotAnEdit(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	stale := func() { // the mirror as it was before our write
		exec(t, w.s, `update issues set labels = array[]::text[], github_labels = array[]::text[] where repo = $1 and number = $2`, w.repo, n)
	}
	stale()
	w.round()
	if !w.open(c.ID) {
		t.Fatal("lag was taken for the owner's edit: the claim was released")
	}
	if w.count(`select count(*) from outbox where order_key = $1 || '#' || $2::text and state = 'pending'`, w.repo, n) != 0 {
		t.Fatal("a repair before the settle time")
	}
	w.rec.Settle = time.Millisecond // the lag has now lasted the settle time
	time.Sleep(10 * time.Millisecond)
	w.round()
	if n := w.count(`select count(*) from outbox where order_key like $1 || '#%' and field = $2 and state = 'pending'`,
		w.repo, "label:owner:"+a); n != 1 {
		t.Fatalf("%d repair rows, want 1", n)
	}
	w.deliver()
	if !w.open(c.ID) || !slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatalf("after the repair: open %v, labels %v", w.open(c.ID), w.labels(n))
	}
}

// Our write is still in the outbox (rule 0): its absence from GitHub is no evidence of anything.
func TestReconcilePendingRowIsNotAnEdit(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	w.poll()
	next, err := w.claims.ClaimNext(context.Background(), a, "", newUUID())
	if err != nil || next.Claim == nil {
		t.Fatal(err)
	}
	// Not delivered (as behind a secondary-limit pause). Even an old label event on GitHub after
	// a stale record must not count while our own write is queued.
	w.rec.Settle = time.Millisecond
	w.round()
	if !w.open(next.Claim.ID) {
		t.Fatal("a pending write's absence released the claim")
	}
	if extra := w.count(`select count(*) from outbox where order_key like $1 || '#%' and field is not null`, w.repo); extra != 2 {
		t.Fatalf("%d field rows, want the claim's 2 and no repair", extra)
	}
	_ = n
}

// A claim whose label write has no confirmed record (lost on a failover) is repaired after the
// settle time, never released for want of evidence.
func TestReconcileRepairsLostWrite(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	exec(t, w.s, `delete from field_writes where repo = $1 and field = $2`, w.repo, "label:owner:"+a)
	exec(t, w.s, `update issues set labels = array[]::text[], github_labels = array[]::text[] where repo = $1 and number = $2`, w.repo, n)
	w.round()
	if !w.open(c.ID) || w.count(`select count(*) from outbox where order_key like $1 || '#%' and state = 'pending'`, w.repo) != 0 {
		t.Fatal("before the settle time: released, or repaired")
	}
	w.rec.Settle = time.Millisecond
	exec(t, w.s, `update claims set opened_at = opened_at - interval '1 second' where id = $1::uuid`, c.ID)
	w.round()
	w.deliver()
	if !w.open(c.ID) || w.count(`select count(*) from field_writes where repo = $1 and field = $2`, w.repo, "label:owner:"+a) != 1 {
		t.Fatal("the lost write was not repaired and confirmed")
	}
}

// An unclaimed issue with two owner labels gets one comment, however many rounds run.
func TestTwoOwnersCommentOnce(t *testing.T) {
	w := newWorld(t)
	n := w.issue("x")
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:me", "owner:codex"}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	for range 3 {
		w.round()
		w.deliver()
	}
	var found int
	for _, c := range w.f.Issue(w.repo, n).Comments {
		if strings.Contains(c.Body, "owner:codex and owner:me") {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("%d comments, want 1", found)
	}
}

// After a release the coordinator made, the label it removed and the Status it set are checked
// too; the owner's later edit of them is the owner's, never undone.
func TestOwnersEditAfterOurReleaseStands(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	if err := w.claims.Release(context.Background(), a, c.ID, c.Fence, newUUID(), ""); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	w.poll()
	laterSecond()
	// The owner puts the agent's label back by hand (an assignment), and Status In Progress.
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:" + a}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	writes := len(w.f.Effects())
	w.rec.Settle = time.Millisecond
	w.round()
	w.deliver()
	if got := len(w.f.Effects()) - writes; got != 0 || !slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatalf("%d writes; labels %v: the owner's edit was undone", got, w.labels(n))
	}
}

// TestReconcileConverges interleaves, at random, the owner's edits in the browser with claims,
// releases, partial deliveries, polls and rounds. After the last edit, within the settle time and
// a few rounds, every open claim's issue shows exactly its agent's label and its Status, and
// further rounds write nothing (DESIGN §1, no ping-pong).
func TestReconcileConverges(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
	for _, seed := range []int64{1, 2} {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			w := newWorld(t)
			w.rec.Settle = 2 * time.Second
			rnd := newRand(seed)
			agents := []string{w.agent(), w.agent()}
			var issues []int
			for i := range 4 {
				issues = append(issues, w.issue(fmt.Sprint("issue ", i)))
			}
			ctx := context.Background()
			w.poll()
			type held struct {
				c     claims.Claim
				agent string
			}
			var open []held
			for step := 0; step < 24; step++ {
				switch rnd.n(7) {
				case 0, 1: // an agent claims
					a := agents[rnd.n(len(agents))]
					if next, err := w.claims.ClaimNext(ctx, a, "", newUUID()); err == nil && next.Claim != nil {
						open = append(open, held{*next.Claim, a})
					}
				case 2: // an agent releases
					if len(open) > 0 {
						i := rnd.n(len(open))
						_ = w.claims.Release(ctx, open[i].agent, open[i].c.ID, open[i].c.Fence, newUUID(), "")
						open = slices.Delete(open, i, i+1)
					}
				case 3: // the owner edits a label, a second after anything before (rule 2, not lag)
					laterSecond()
					n := issues[rnd.n(len(issues))]
					switch rnd.n(2) {
					case 0:
						if ls := w.labels(n); len(ls) > 0 {
							_, _ = w.owner.RemoveLabel(ctx, github.Repo(w.repo), n, ls[rnd.n(len(ls))])
						}
					case 1:
						_, _, _ = w.owner.AddLabels(ctx, github.Repo(w.repo), n, []string{"owner:me"})
					}
				case 4: // the owner moves a Status
					laterSecond()
					items, _ := w.owner.BoardItems(ctx, w.ids.Login, 1)
					if len(items) > 0 {
						it := items[rnd.n(len(items))]
						st := statuses[rnd.n(3)] // Backlog, Todo or In Progress
						_, _ = w.owner.SetSingleSelect(ctx, w.ids.ProjectID, it.ItemID, w.ids.Status.ID, w.ids.Status.Options[st])
					}
				case 5: // some of the outbox goes out
					for range rnd.n(4) {
						_, _ = w.worker.DeliverOne(ctx)
					}
				case 6:
					w.poll()
					w.round()
				}
			}
			// Quiet: no more edits. Let it settle.
			time.Sleep(w.rec.Settle)
			for range 4 {
				w.deliver()
				w.poll()
				w.round()
				w.deliver()
				w.poll()
				time.Sleep(200 * time.Millisecond)
			}
			// Every open claim is visible on GitHub as its agent's, and nothing else.
			var rows []struct {
				issue int
				agent string
				state string
			}
			_ = w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				r, err := tx.Query(ctx, `select issue, agent, state from claims where repo = $1 and closed_at is null`, w.repo)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var x struct {
						issue int
						agent string
						state string
					}
					if err := r.Scan(&x.issue, &x.agent, &x.state); err != nil {
						return err
					}
					rows = append(rows, x)
				}
				return r.Err()
			})
			for _, c := range rows {
				var owners []string
				for _, l := range w.labels(c.issue) {
					if strings.HasPrefix(l, "owner:") {
						owners = append(owners, l)
					}
				}
				if !slices.Equal(owners, []string{"owner:" + c.agent}) || w.status(c.issue) != "In Progress" {
					t.Errorf("#%d claimed by %s: owners %v, Status %q", c.issue, c.agent, owners, w.status(c.issue))
				}
			}
			writes := len(w.f.Effects())
			for range 3 {
				w.round()
				w.deliver()
				w.poll()
			}
			if got := len(w.f.Effects()) - writes; got != 0 {
				t.Fatalf("%d writes after it settled: ping-pong", got)
			}
			// No ping-pong in the strong sense: on an issue nobody claimed after the owner's last
			// edit of it, no coordinator write of a label or Status follows that edit.
			lastOwner := map[int]time.Time{}
			for _, e := range w.f.Effects() {
				if e.Actor == "owner" && e.Repo == w.repo && e.Kind != "board.add" {
					lastOwner[e.Number] = e.At
				}
			}
			for n, at := range lastOwner {
				// A claim opened, or closed by the coordinator itself (a release, not the owner's
				// edit), after the owner's edit is a state change of the coordinator's own: its
				// writes are allowed (DESIGN §1, "No ping-pong", case a).
				if w.count(`select count(*) from claims where repo = $1 and issue = $2
					and (opened_at > $3 or (closed_at > $3 and close_reason <> 'owner-edit'))`, w.repo, n, at) > 0 {
					continue
				}
				// Also allowed, and named in DESIGN §1: a write queued before the owner's edit and
				// delivered after it (the coordinator's own earlier state change, sent in order).
				queuedBefore := w.count(`select count(*) from outbox where order_key = $1 || '#' || $2::text
					and field is not null and created_at <= $3 and done_at >= $3`, w.repo, n, at) > 0
				for _, e := range w.f.Effects() {
					if e.Actor != "owner" && e.Repo == w.repo && e.Number == n && e.At.After(at) && !queuedBefore &&
						(e.Kind == "label.add" || e.Kind == "label.remove" || e.Kind == "field") {
						t.Errorf("#%d: the coordinator wrote %s %s after the owner's last edit", n, e.Kind, e.Detail)
					}
				}
			}
			t.Logf("%d open claims at the end, %d issues edited by the owner", len(rows), len(lastOwner))
		})
	}
}

// rnd is a small seeded generator, so a failing seed can be replayed.
type rnd struct{ x uint64 }

func newRand(seed int64) *rnd { return &rnd{uint64(seed)*2654435761 + 1} }

func (r *rnd) n(k int) int {
	r.x ^= r.x << 13
	r.x ^= r.x >> 7
	r.x ^= r.x << 17
	return int(r.x % uint64(k))
}

// Rule 0 where it decides: the owner moved Status by hand, and since then the coordinator queued a
// newer Status of its own (the claim went to review, as the PR flow does). The queued write is
// newer than the edit: it goes out, and the older edit does not release the claim.
func TestReconcilePendingWriteWinsOverOlderEdit(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	items, _ := w.owner.BoardItems(context.Background(), w.ids.Login, 1)
	if _, err := w.owner.SetSingleSelect(context.Background(), w.ids.ProjectID, items[0].ItemID, w.ids.Status.ID, w.ids.Status.Options["Backlog"]); err != nil {
		t.Fatal(err)
	}
	w.poll() // the mirror now shows the owner's Backlog
	// The claim goes to review, and its Status write is queued (not yet delivered).
	err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update claims set state = 'review', lease_until = null where id = $1::uuid`, c.ID); err != nil {
			return err
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: w.repo, Issue: n, Payload: outbox.BoardField{Project: w.ids.ProjectID,
			ContentID: w.f.Issue(w.repo, n).NodeID, FieldID: w.ids.Status.ID, FieldName: "Status",
			OptionID: w.ids.Status.Options["In Review"], OptionName: "In Review"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	w.round()
	if !w.open(c.ID) {
		t.Fatal("an edit older than our queued write released the claim")
	}
	w.deliver()
	if w.status(n) != "In Review" {
		t.Fatalf("Status %q", w.status(n))
	}
}

// blockedBy links n as blocked by m on the fake (as the owner does in the browser).
func (w *world) blockedBy(n, m int) {
	w.t.Helper()
	if _, err := w.owner.AddBlockedBy(context.Background(), github.Repo(w.repo), n, w.f.Issue(w.repo, m).ID); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) comments(n int, containing string) int {
	k := 0
	for _, c := range w.f.Issue(w.repo, n).Comments {
		if strings.Contains(c.Body, containing) {
			k++
		}
	}
	return k
}

// A link to an open blocker puts `blocked` on; someone taking it off while the blocker is open gets
// it back with one comment, however often they do it (the owner's action is not repeated by us).
func TestReconcileBlockedLabelRestoredOnce(t *testing.T) {
	w := newWorld(t)
	a, b := w.issue("a"), w.issue("b")
	w.blockedBy(a, b)
	w.poll()
	w.round()
	w.deliver()
	if !slices.Contains(w.labels(a), "blocked") || w.comments(a, "`blocked` is back") != 0 {
		t.Fatalf("after the link: labels %v, %d comments", w.labels(a), w.comments(a, "`blocked` is back"))
	}
	for range 2 {
		laterSecond()
		if _, err := w.owner.RemoveLabel(context.Background(), github.Repo(w.repo), a, "blocked"); err != nil {
			t.Fatal(err)
		}
		w.poll()
		w.round()
		w.deliver()
	}
	if !slices.Contains(w.labels(a), "blocked") {
		t.Fatal("blocked was not put back while the blocker is open")
	}
	if got := w.comments(a, "`blocked` is back"); got != 1 {
		t.Fatalf("%d comments, want 1", got)
	}
}

// A link to what the mirror holds as a pull request never closes, for the label as for the claimer.
func TestReconcileBlockedByALinkedClosedPullRequest(t *testing.T) {
	w := newWorld(t)
	a, b := w.issue("a"), w.issue("b")
	w.blockedBy(a, b)
	w.poll()
	exec(t, w.s, `update issues set is_pr = true, state = 'closed' where repo = $1 and number = $2`, w.repo, b)
	w.round()
	w.deliver()
	if !slices.Contains(w.labels(a), "blocked") {
		t.Fatal("no label for a link to a closed pull request")
	}
}

// Our `blocked` goes once the last link is gone; one the owner set by hand without a link stays.
func TestReconcileBlockedFollowsTheLinks(t *testing.T) {
	w := newWorld(t)
	a, b, c := w.issue("a"), w.issue("b"), w.issue("c")
	w.blockedBy(a, b)
	w.poll()
	w.round()
	w.deliver()
	if !slices.Contains(w.labels(a), "blocked") {
		t.Fatal("no label for an open blocker")
	}
	w.f.RemoveBlockedBy(w.repo, a, w.f.Issue(w.repo, b).ID)
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), c, []string{"blocked"}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if slices.Contains(w.labels(a), "blocked") {
		t.Fatal("our blocked stayed after the last link was removed")
	}
	if !slices.Contains(w.labels(c), "blocked") {
		t.Fatal("the owner's own blocked (no link) was removed")
	}
}

// ABA: a release's label removal was lost (our record still says we added it), then the owner
// removes the label and puts it back as their own assignment. The later change is the owner's:
// the label stays.
func TestReconcileOwnersReaddedLabelIsNotAMissingWrite(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	exec(t, w.s, `update claims set closed_at = now(), close_reason = 'released', lease_until = null where id = $1::uuid`, c.ID)
	laterSecond()
	ctx := context.Background()
	if _, err := w.owner.RemoveLabel(ctx, github.Repo(w.repo), n, "owner:"+a); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.owner.AddLabels(ctx, github.Repo(w.repo), n, []string{"owner:" + a}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	for range 2 {
		w.round()
		w.deliver()
	}
	if !slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatal("the owner's re-added label was removed as a missing write")
	}
}

// An issue the owner took off the board is not put back by a Status repair; and Done is GitHub's
// automation, never taken for the owner's edit.
func TestReconcileStatusOnlyOnTheBoard(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	exec(t, w.s, `delete from board_items where board = $1`, w.ids.Login+"/1") // as if removed from the board
	w.rec.Settle = time.Millisecond
	w.round()
	w.deliver()
	if w.count(`select count(*) from outbox where order_key = $1 || '#' || $2::text and field = 'board:Status' and state = 'done'`, w.repo, n) != 1 {
		t.Fatal("a Status write after the item left the board")
	}
	w.poll() // the item is still on the fake's board: Done there, as GitHub's automation does
	items, _ := w.owner.BoardItems(context.Background(), w.ids.Login, 1)
	laterSecond()
	if _, err := w.owner.SetSingleSelect(context.Background(), w.ids.ProjectID, items[0].ItemID, w.ids.Status.ID, w.ids.Status.Options["Done"]); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	if !w.open(c.ID) {
		t.Fatal("Done (GitHub's automation) was taken for the owner's edit")
	}
}

// After our own removal of `blocked` (the links went), a new open blocker brings it back without a
// comment: nobody took it off by hand.
func TestReconcileNoCommentAfterOurOwnRemoval(t *testing.T) {
	w := newWorld(t)
	a, b, c := w.issue("a"), w.issue("b"), w.issue("c")
	w.blockedBy(a, b)
	w.poll()
	w.round()
	w.deliver()
	w.f.RemoveBlockedBy(w.repo, a, w.f.Issue(w.repo, b).ID)
	w.poll()
	w.round()
	w.deliver()
	if slices.Contains(w.labels(a), "blocked") {
		t.Fatal("our blocked stayed without links")
	}
	laterSecond()
	w.blockedBy(a, c)
	w.poll()
	w.round()
	w.deliver()
	if !slices.Contains(w.labels(a), "blocked") || w.comments(a, "`blocked` is back") != 0 {
		t.Fatalf("labels %v, %d comments: want the label and no comment", w.labels(a), w.comments(a, "`blocked` is back"))
	}
}

// The owner puts `blocked` on again after our write, without a link: the owner's, it stays.
func TestReconcileOwnersLaterBlockedStays(t *testing.T) {
	w := newWorld(t)
	a, b := w.issue("a"), w.issue("b")
	w.blockedBy(a, b)
	w.poll()
	w.round()
	w.deliver()
	laterSecond()
	ctx := context.Background()
	if _, err := w.owner.RemoveLabel(ctx, github.Repo(w.repo), a, "blocked"); err != nil {
		t.Fatal(err)
	}
	w.f.RemoveBlockedBy(w.repo, a, w.f.Issue(w.repo, b).ID)
	if _, _, err := w.owner.AddLabels(ctx, github.Repo(w.repo), a, []string{"blocked"}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	for range 2 {
		w.round()
		w.deliver()
	}
	if !slices.Contains(w.labels(a), "blocked") {
		t.Fatal("the owner's own later blocked was removed")
	}
}

// A decision is checked again under the locks: the owner's edit would release the claim, but
// between the snapshot and the decision the claim moved on (its newer Status was queued). The
// stale decision is dropped; the claim stays.
func TestDecisionCheckedAgainUnderTheLocks(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	items, _ := w.owner.BoardItems(context.Background(), w.ids.Login, 1)
	if _, err := w.owner.SetSingleSelect(context.Background(), w.ids.ProjectID, items[0].ItemID, w.ids.Status.ID, w.ids.Status.Options["Backlog"]); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.rec.beforeDecide = func() {
		err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `update claims set state = 'review', lease_until = null where id = $1::uuid`, c.ID); err != nil {
				return err
			}
			return outbox.Enqueue(ctx, tx, outbox.Write{Repo: w.repo, Issue: n, Payload: outbox.BoardField{Project: w.ids.ProjectID,
				ContentID: w.f.Issue(w.repo, n).NodeID, FieldID: w.ids.Status.ID, FieldName: "Status",
				OptionID: w.ids.Status.Options["In Review"], OptionName: "In Review"}})
		})
		if err != nil {
			t.Error(err)
		}
	}
	w.round()
	if !w.open(c.ID) {
		t.Fatal("a decision made on a stale snapshot released the claim")
	}
}

func TestDeadCloseRepairsLostTodo(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("dead session")
	c := w.claimDelivered(a)
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return w.claims.CloseForEvent(ctx, tx, c.ID, "dead", "The session died; released", true)
	}); err != nil {
		t.Fatal(err)
	}
	w.deliver()
	w.poll()
	// The confirmed Todo write disappears from the mirror; its old value is lag,
	// not a newer owner edit. Reconcile must include this dead claim in lookback.
	exec(t, w.s, `update board_items set fields=jsonb_set(fields, '{Status}',
  jsonb_build_object('Name','In Progress','UpdatedAt',now()-interval '1 hour'))
  where board=$1 and repo=$2 and number=$3`, w.ids.Login+"/1", w.repo, n)
	w.rec.Settle = time.Millisecond
	time.Sleep(10 * time.Millisecond)
	w.round()
	if got := w.count(`select count(*) from outbox where order_key=$1||'#'||$2::text
  and field='board:Status' and state='pending'`, w.repo, n); got != 1 {
		t.Fatalf("Todo repairs=%d, want 1", got)
	}
	w.deliver()
	if w.status(n) != "Todo" {
		t.Fatalf("status=%s", w.status(n))
	}
}

// Outside the write scope reconcile's writes are held, and a held write counts as queued: the
// same decision is recorded once, not again every round ( review).
func TestReconcileRecordsAHeldWriteOnce(t *testing.T) {
	w := newWorld(t)
	scoped := w.s.WithSession(store.Session{Deployment: "test", WriteScope: `[]`}) // nothing writable
	w.rec.Store, w.worker.Store = scoped, scoped
	a, b := w.issue("a"), w.issue("b")
	w.blockedBy(a, b)
	w.poll()
	for range 3 {
		w.round()
		w.deliver()
	}
	if slices.Contains(w.labels(a), "blocked") {
		t.Fatal("a write outside the scope reached GitHub")
	}
	if n := w.count(`select count(*) from outbox where order_key = $1 and field = 'label:blocked'`, fmt.Sprintf("%s#%d", w.repo, a)); n != 1 {
		t.Fatalf("%d rows for one held decision over three rounds, want 1", n)
	}
}

// In a public repository a claim's label is the neutral one: in step it is left alone, and the
// owner taking it off releases the claim, as with the agent's own label elsewhere.
func TestPublicOwnerLabel(t *testing.T) {
	w := newWorld(t)
	w.claims.Public = func(string) bool { return true }
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	writes := len(w.f.Effects())
	for range 2 {
		w.round()
		w.deliver()
	}
	if !w.open(c.ID) || len(w.f.Effects()) != writes || !slices.Contains(w.labels(n), "owner:agent") ||
		slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatalf("open %v, %d new writes, labels %v", w.open(c.ID), len(w.f.Effects())-writes, w.labels(n))
	}
	laterSecond()
	if _, err := w.owner.RemoveLabel(context.Background(), github.Repo(w.repo), n, "owner:agent"); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if w.open(c.ID) || slices.Contains(w.labels(n), "owner:agent") {
		t.Fatalf("open %v after the owner took the label off; labels %v", w.open(c.ID), w.labels(n))
	}
}

// An assigned issue claimed in a public repository: until the claim's removal of the /assign
// label is delivered and mirrored, the issue shows both labels, and that is not a reassignment.
func TestPublicClaimOfAnAssignedIssue(t *testing.T) {
	w := newWorld(t)
	w.claims.Public = func(string) bool { return true }
	a := w.agent()
	n := w.issue("x")
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:" + a}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	c := w.claimDelivered(a)
	// The label's last change on GitHub is a removal a second after the claim's own write (as
	// when the claim's removal of the /assign label is delivered late), and the mirror lags: it
	// still shows that label beside the neutral one.
	laterSecond()
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:" + a}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.owner.RemoveLabel(context.Background(), github.Repo(w.repo), n, "owner:"+a); err != nil {
		t.Fatal(err)
	}
	exec(t, w.s, `update issues set labels = array['owner:agent', 'owner:' || $3], github_labels = array['owner:agent', 'owner:' || $3] where repo = $1 and number = $2`, w.repo, n, a)
	exec(t, w.s, `update claims set opened_at = now() - interval '1 hour' where id = $1::uuid`, c.ID)
	for range 2 {
		w.round()
		w.deliver()
	}
	if !w.open(c.ID) {
		t.Fatal("the claim was released by its own removal of the /assign label")
	}
}

// The neutral label of public claims is nobody's: beside a private claim it is no other owner
// (the claim stays), and beside one assignment it is not a second owner (no comment).
func TestNeutralLabelIsNoOwner(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"owner:agent"}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	c := w.claimDelivered(a)
	// Long settled: our write confirmed an hour ago, the claim as old.
	exec(t, w.s, `update claims set opened_at = now() - interval '1 hour' where id = $1::uuid`, c.ID)
	exec(t, w.s, `update field_writes set confirmed_at = now() - interval '1 hour', written_at = now() - interval '1 hour'`)
	for range 2 {
		w.round()
		w.deliver()
	}
	if !w.open(c.ID) {
		t.Fatal("a private claim was released for the neutral label beside it")
	}
	m := w.issue("y")
	if _, _, err := w.owner.AddLabels(context.Background(), github.Repo(w.repo), m, []string{"owner:agent", "owner:" + a}); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.round()
	w.deliver()
	if got := w.comments(m, "nobody takes it"); got != 0 {
		t.Fatalf("%d two-owners comments for the neutral label and one assignment", got)
	}
}

// Upgrading with an open public claim made before: it carries the agent's own label; it goes on,
// and reconcile adds the neutral label.
func TestPublicClaimMadeBeforeTheUpgrade(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a) // private then: owner:<a>
	exec(t, w.s, `update claims set opened_at = now() - interval '1 hour' where id = $1::uuid`, c.ID)
	exec(t, w.s, `update field_writes set confirmed_at = now() - interval '1 hour', written_at = now() - interval '1 hour'`)
	w.claims.Public = func(string) bool { return true } // the upgrade
	for range 3 {
		w.round()
		w.deliver()
		w.poll()
	}
	if !w.open(c.ID) || !slices.Contains(w.labels(n), "owner:agent") {
		t.Fatalf("open %v, labels %v", w.open(c.ID), w.labels(n))
	}
}

func (w *world) trusted(n int) []string {
	w.t.Helper()
	var l []string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select labels from issues where repo = $1 and number = $2`, w.repo, n).Scan(&l)
	}); err != nil {
		w.t.Fatal(err)
	}
	return l
}

// A label the workers' account adds is not acted on: it is in the mirror of what GitHub shows
// and not among the labels decisions use.
func TestLabelsOfTheWorkersAccountAreNotActedOn(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	a := w.issue("a")
	for _, l := range []string{"changes-requested", "who:human-only", "urgent", "needs-template", "owner:other"} {
		if _, _, err := w.workers.AddLabels(ctx, github.Repo(w.repo), a, []string{l}); err != nil {
			t.Fatal(err)
		}
	}
	w.poll()
	if got := w.trusted(a); len(got) != 0 {
		t.Fatalf("the workers' labels count: %v", got)
	}
	if got := w.count(`select count(*) from issues where repo = $1 and number = $2 and cardinality(github_labels) = 5`, w.repo, a); got != 1 {
		t.Fatal("the mirror lost what GitHub shows")
	}
}

// `urgent` puts an issue first in the order of claims; the same label from the workers' account
// does not.
func TestUrgentIsTheOwnersAlone(t *testing.T) {
	for _, by := range []string{"owner", "workers"} {
		t.Run(by, func(t *testing.T) {
			w := newWorld(t)
			a, b := w.issue("a"), w.issue("b") // a is first on the board
			client := w.owner
			want := b
			if by == "workers" {
				client, want = w.workers, a
			}
			if _, _, err := client.AddLabels(context.Background(), github.Repo(w.repo), b, []string{"urgent"}); err != nil {
				t.Fatal(err)
			}
			w.poll()
			next, err := w.claims.ClaimNext(context.Background(), w.agent(), "", newUUID())
			if err != nil || next.Claim == nil || next.Claim.Issue != want {
				t.Fatalf("claimed %+v, want #%d: %v", next, want, err)
			}
		})
	}
}

// `who:human-only` keeps agents off an issue; the same label from the workers' account does not.
func TestHumanOnlyIsTheOwnersAlone(t *testing.T) {
	for _, by := range []string{"owner", "workers"} {
		t.Run(by, func(t *testing.T) {
			w := newWorld(t)
			a := w.issue("a")
			client, claimed := w.owner, false
			if by == "workers" {
				client, claimed = w.workers, true
			}
			if _, _, err := client.AddLabels(context.Background(), github.Repo(w.repo), a, []string{"who:human-only"}); err != nil {
				t.Fatal(err)
			}
			w.poll()
			next, err := w.claims.ClaimNext(context.Background(), w.agent(), "", newUUID())
			if err != nil || (next.Claim != nil) != claimed {
				t.Fatalf("claim %+v, want claimed=%v: %v", next, claimed, err)
			}
		})
	}
}

// `changes-requested` is what starts a review round again: a claim in review is marked for one
// when the owner puts the label on, and not when the workers' account does.
func TestChangesRequestedIsTheOwnersAlone(t *testing.T) {
	for _, by := range []string{"owner", "workers"} {
		t.Run(by, func(t *testing.T) {
			w := newWorld(t)
			n := w.issue("x")
			c := w.claimDelivered(w.agent())
			exec(t, w.s, `update claims set state = 'review', lease_until = null, pull_number = 7 where id = $1::uuid`, c.ID)
			client := w.owner
			if by == "workers" {
				client = w.workers
			}
			if _, _, err := client.AddLabels(context.Background(), github.Repo(w.repo), n, []string{"changes-requested"}); err != nil {
				t.Fatal(err)
			}
			w.poll()
			if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				return w.claims.ObserveChangesRequested(ctx, tx, w.repo, []int{n})
			}); err != nil {
				t.Fatal(err)
			}
			got := w.count(`select count(*) from claims where id = $1::uuid and changes_requested`, c.ID) == 1
			if got != (by == "owner") {
				t.Fatalf("changes_requested = %v after the label from %s", got, by)
			}
		})
	}
}

// `blocked` taken off by the workers' account while a blocker is open is put back, and the
// mirror's decisions never saw it go.
func TestBlockedRemovedByTheWorkersAccountIsRestored(t *testing.T) {
	w := newWorld(t)
	a, b := w.issue("a"), w.issue("b")
	w.blockedBy(a, b)
	w.poll()
	w.round()
	w.deliver()
	laterSecond()
	if _, err := w.workers.RemoveLabel(context.Background(), github.Repo(w.repo), a, "blocked"); err != nil {
		t.Fatal(err)
	}
	w.poll()
	if !slices.Contains(w.trusted(a), "blocked") {
		t.Fatalf("decisions saw the removal: %v", w.trusted(a))
	}
	w.rec.Settle = time.Millisecond // the removal looks like lag until it has lasted the settle time
	time.Sleep(10 * time.Millisecond)
	w.round()
	w.deliver()
	if !slices.Contains(w.labels(a), "blocked") {
		t.Fatalf("blocked was not put back: %v", w.labels(a))
	}
}

// The workers' account taking the owner label off an open claim is nobody's edit: the claim
// stays, and the label is put back.
func TestOwnerLabelRemovedByTheWorkersAccountIsRepaired(t *testing.T) {
	w := newWorld(t)
	a := w.agent()
	n := w.issue("x")
	c := w.claimDelivered(a)
	laterSecond()
	if _, err := w.workers.RemoveLabel(context.Background(), github.Repo(w.repo), n, "owner:"+a); err != nil {
		t.Fatal(err)
	}
	w.poll()
	w.rec.Settle = time.Millisecond // the removal looks like lag until it has lasted the settle time
	time.Sleep(10 * time.Millisecond)
	w.round()
	w.deliver()
	if !w.open(c.ID) {
		t.Fatal("the claim was released by the workers' account's edit")
	}
	if !slices.Contains(w.labels(n), "owner:"+a) {
		t.Fatalf("the label was not put back: %v", w.labels(n))
	}
}
