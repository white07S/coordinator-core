package poller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

type handlerFunc func(context.Context, pgx.Tx, Event) error

func (f handlerFunc) Handle(ctx context.Context, tx pgx.Tx, e Event) error { return f(ctx, tx, e) }

type env struct {
	t    *testing.T
	s    *store.Store
	f    *fake.GitHub
	p    *Poller
	repo string
	name string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := storetest.Open(t)
	f := fake.New()
	t.Cleanup(f.Close)
	name := storetest.Name(t)
	repo := "t/" + name
	f.AddRepo(repo)
	f.AddProject("PVT_test", name, 1, map[string][]string{"Status": {"Todo", "In Progress"}})
	e := &env{t: t, s: s, f: f, repo: repo, name: name}
	e.exec(`insert into leader(name) values($1)`, name)
	lease := leader.New(s, name, 5*time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	e.p = &Poller{Store: s, Leader: lease,
		GitHub:   github.New("test", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond}),
		Config:   Config{Repositories: []github.Repo{github.Repo(repo)}, BoardLogin: name, BoardNumber: 1},
		Handlers: map[Kind]Handler{}}
	t.Cleanup(func() { e.cleanup() })
	return e
}

func (e *env) cleanup() {
	for _, table := range []string{"issues", "pull_requests", "dependencies", "issue_state", "audit_log"} {
		e.exec(`delete from `+table+` where repo=$1`, e.repo)
	}
	e.exec(`delete from board_items where board=$1`, e.p.boardKey())
	e.exec(`delete from cursors where repo=$1 or repo=$2`, e.repo, e.p.boardKey())
	e.exec(`delete from inbox where source_id like $1 || ':%'`, e.repo)
	e.exec(`delete from outbox where order_key like $1 || '#%'`, e.repo)
	e.exec(`delete from leader where name=$1`, e.name)
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) query(dest any, sql string, args ...any) {
	e.t.Helper()
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest)
	}); err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) count(want int, sql string, args ...any) {
	e.t.Helper()
	var n int
	e.query(&n, sql, args...)
	if n != want {
		e.t.Fatalf("count=%d want %d: %s", n, want, sql)
	}
}
func (e *env) poll() {
	e.t.Helper()
	if err := e.p.Poll(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) replies(kinds ...Kind) {
	for _, kind := range kinds {
		e.p.Handlers[kind] = handlerFunc(func(ctx context.Context, tx pgx.Tx, event Event) error {
			return outbox.Enqueue(ctx, tx, outbox.Write{Repo: string(event.Repo), Issue: event.Number,
				Key: "test:" + string(event.Kind) + ":" + event.SourceID, Payload: outbox.Comment{Body: "handled " + event.SourceID}})
		})
	}
}
func (e *env) comments(n int, cs ...fake.Comment) {
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.Comments = append(is.Comments, cs...) })
}
func comment(id int64, at time.Time) fake.Comment {
	return fake.Comment{ID: id, Body: "/approve", CreatedAt: at, UpdatedAt: at}
}

func TestPollerIncremental(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "old", "type:feature")
	old := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.UpdatedAt = old })
	e.poll()
	at := old.Add(20 * time.Minute)
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.Title = "new"; is.Labels = []string{"owner:me"}; is.UpdatedAt = at })
	e.poll()
	e.count(1, `select count(*) from issues where repo=$1 and title='new' and labels=array['owner:me'] and database_id>0 and node_id<>''`, e.repo)
	var cursor time.Time
	e.query(&cursor, `select since from cursors where repo=$1 and stream='issues'`, e.repo)
	if !cursor.Equal(at) {
		t.Fatalf("cursor %s want %s", cursor, at)
	}
	var sawSince atomic.Bool
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path == "/repos/"+e.repo+"/issues" && r.URL.Query().Get("since") == at.Add(-overlap).Format(time.RFC3339) {
			sawSince.Store(true)
		}
	})
	e.poll()
	e.poll() // identical watermark/URL now uses ETags
	if !sawSince.Load() || e.f.NotModified() == 0 {
		t.Fatal("missing incremental since or conditional reads")
	}
}

func TestPollerOverlapCatchesLateEvent(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	at := time.Now().UTC().Truncate(time.Second)
	e.comments(n, comment(20, at))
	e.poll()
	// This event becomes visible after a newer event advanced the watermark.
	e.comments(n, comment(19, at.Add(-4*time.Minute)), comment(18, at.Add(-6*time.Minute)))
	e.poll()
	e.poll()
	e.count(2, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	e.count(2, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", e.repo, n))
}

func TestDuplicatedAndReorderedEvents(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	e.replies(IssueComment, PullReview, PullOpened, PullMerged, PullClosed)
	n := e.f.AddIssue(e.repo, "issue")
	pr := e.f.AddIssue(e.repo, "PR")
	e.seedCursor(e.repo, fmt.Sprintf("reviews:%d", pr))
	at := time.Now().UTC().Truncate(time.Second)
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) {
		is.IsPR = true
		is.HeadRef = "14-poller"
		is.Reviews = []fake.Review{{ID: 60, State: "COMMENTED", SubmittedAt: at}, {ID: 61, State: "APPROVED", SubmittedAt: at.Add(time.Second)}}
	})
	e.comments(n, comment(10, at), comment(11, at.Add(time.Second)), comment(12, at.Add(2*time.Second)))
	e.f.EventDelivery(true, true)
	e.poll()
	e.poll()
	e.count(6, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	e.count(6, `select count(*) from outbox where order_key like $1 || '#%'`, e.repo)
	var order []string
	e.query(&order, `select array_agg(idem_key order by id) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", e.repo, n))
	for i, key := range order {
		if want := fmt.Sprintf("test:issue_comment:%s:%d", e.repo, 10+i); key != want {
			t.Fatalf("delivery order %v", order)
		}
	}
	// A review on a tracked PR is read even when the PR's updated_at is unchanged.
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) {
		is.Reviews = append(is.Reviews, fake.Review{ID: 62, State: "COMMENTED", SubmittedAt: at.Add(3 * time.Second)})
	})
	e.poll()
	e.count(3, `select count(*) from inbox where source='pull_review' and source_id like $1 || ':%'`, e.repo)
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) { is.State = "closed"; is.MergedAt = &at; is.UpdatedAt = at.Add(4 * time.Second) })
	e.poll()
	e.poll()
	e.count(1, `select count(*) from inbox where source='pull_merged' and source_id like $1 || ':%'`, e.repo)
	e.count(0, `select count(*) from inbox where source='pull_closed' and source_id like $1 || ':%'`, e.repo)
	e.count(1, `select count(*) from pull_requests where repo=$1 and state='closed' and merged_at is not null and head_ref='14-poller'`, e.repo)
	// Replaying an older open reading neither regresses the mirror nor emits an opened event.
	delete(e.p.Handlers, PullOpened)
	e.exec(`delete from inbox where source='pull_opened' and source_id like $1 || ':%'`, e.repo)
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) { is.State = "open"; is.MergedAt = nil; is.UpdatedAt = at })
	e.replies(PullOpened)
	e.poll()
	e.count(0, `select count(*) from inbox where source='pull_opened' and source_id like $1 || ':%'`, e.repo)
}

func TestCommandOnceAcrossCrash(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	e.comments(n, comment(10, time.Now()))
	crash := errors.New("crash between handling and cursor")
	e.p.beforeCursor = func(stream string) error {
		if stream == "comments" {
			return crash
		}
		return nil
	}
	if err := e.p.Poll(context.Background()); !errors.Is(err, crash) {
		t.Fatalf("got %v", err)
	}
	e.count(1, `select count(*) from inbox where source_id=$1`, e.repo+":10")
	e.assertSeedCursor("comments")
	restarted := *e.p
	restarted.beforeCursor = nil
	restarted.rebuilt = nil
	e.p = &restarted
	e.poll()
	e.poll()
	e.count(1, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", e.repo, n))
	w := outbox.Worker{Store: e.s, GitHub: e.p.GitHub, Leader: e.p.Leader, Scopes: []string{e.repo}}
	if did, err := w.DeliverOne(context.Background()); !did || err != nil {
		t.Fatalf("delivery %v %v", did, err)
	}
	if len(e.f.Issue(e.repo, n).Comments) != 2 {
		t.Fatal("command reply not delivered exactly once")
	}
}

func TestHandlerRollbackAndAbsentHandler(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	n := e.f.AddIssue(e.repo, "issue")
	e.comments(n, comment(10, time.Now()))
	e.poll()
	e.count(0, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	fail := errors.New("handler failure")
	e.p.Handlers[IssueComment] = handlerFunc(func(ctx context.Context, tx pgx.Tx, event Event) error {
		if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: e.repo, Issue: n, Key: e.repo + ":rollback", Payload: outbox.Comment{Body: "reply"}}); err != nil {
			return err
		}
		return fail
	})
	if err := e.p.Poll(context.Background()); !errors.Is(err, fail) {
		t.Fatalf("got %v", err)
	}
	e.count(0, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	e.count(0, `select count(*) from outbox where order_key like $1 || '#%'`, e.repo)
	e.replies(IssueComment)
	e.poll()
	e.count(1, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
}

func TestPRCommentIsNotCommand(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	pr := e.f.AddIssue(e.repo, "PR")
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) { is.IsPR = true })
	e.comments(pr, comment(10, time.Now()))
	own := comment(11, time.Now())
	own.Body += "\n<!-- coordinator:reply -->"
	e.comments(n, own, comment(12, time.Now()))
	e.poll()
	e.count(1, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	e.count(1, `select count(*) from inbox where source_id=$1`, e.repo+":12")
}

func TestMirrorIgnoresOlderReading(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "new", "owner:me")
	at := time.Now().UTC().Truncate(time.Second)
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.UpdatedAt = at; is.Body = "new body" })
	item, _, err := e.p.GitHub.AddToBoard(context.Background(), "PVT_test", e.f.Issue(e.repo, n).NodeID)
	if err != nil {
		t.Fatal(err)
	}
	setBoard := func(itemAt, fieldAt, boardAt time.Time, value string) {
		e.f.EditProject("PVT_test", func(p *fake.Project) {
			p.UpdatedAt = boardAt
			p.Items[0].UpdatedAt = itemAt
			p.Items[0].Values[fake.FieldID("Status")] = fake.Value{OptionID: fake.OptionID("Status", value), UpdatedAt: fieldAt}
		})
	}
	setBoard(at, at, at, "In Progress")
	e.poll()
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.Title = "old"
		is.Body = "old body"
		is.Labels = nil
		is.UpdatedAt = at.Add(-time.Minute)
	})
	setBoard(at.Add(-time.Minute), at.Add(-time.Minute), at.Add(-time.Minute), "Todo")
	e.poll()
	e.count(1, `select count(*) from issues where repo=$1 and title='new' and body='new body' and labels=array['owner:me']`, e.repo)
	e.count(1, `select count(*) from board_items where board=$1 and item_id=$2 and fields->'Status'->>'Name'='In Progress'`, e.p.boardKey(), item)
	// Even a newer item reading must not overwrite a newer individual field reading.
	setBoard(at.Add(time.Minute), at.Add(-time.Minute), at.Add(time.Minute), "Todo")
	e.poll()
	e.count(1, `select count(*) from board_items where board=$1 and fields->'Status'->>'Name'='In Progress'`, e.p.boardKey())
	e.f.EditProject("PVT_test", func(p *fake.Project) { p.UpdatedAt = at.Add(2 * time.Minute); p.Items = nil })
	e.poll()
	e.count(0, `select count(*) from board_items where board=$1`, e.p.boardKey())
}

func TestDependenciesRefreshWithoutIssueUpdate(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "blocked")
	blocker := e.f.AddIssue(e.repo, "blocker")
	e.poll()
	before := e.f.Issue(e.repo, n).UpdatedAt
	id := e.f.Issue(e.repo, blocker).ID
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.BlockedBy = []int64{id} })
	e.poll()
	if !e.f.Issue(e.repo, n).UpdatedAt.Equal(before) {
		t.Fatal("fixture advanced issue timestamp")
	}
	e.count(1, `select count(*) from dependencies where repo=$1 and issue=$2 and blocker_issue=$3`, e.repo, n, blocker)
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.BlockedBy = nil })
	// An ordinary incremental round must remove an obsolete edge.
	e.poll()
	e.count(0, `select count(*) from dependencies where repo=$1`, e.repo)
}

func TestNotLeaderWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	e.comments(n, comment(10, time.Now()))
	if err := e.p.Leader.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	e.f.BeforeRead(func(*http.Request) { reads.Add(1) })
	if err := e.p.Poll(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("got %v", err)
	}
	if reads.Load() != 0 {
		t.Fatal("not leader made GitHub calls")
	}
	for _, table := range []string{"issues", "pull_requests", "dependencies", "cursors"} {
		e.count(0, `select count(*) from `+table+` where repo=$1`, e.repo)
	}
	e.count(0, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
}

func TestNoNetworkInTransaction(t *testing.T) {
	e := newEnv(t)
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	e.comments(n, comment(10, time.Now()))
	e.f.BeforeRead(func(*http.Request) {
		// Guard holds FOR SHARE for the whole transaction. A request under that transaction
		// would make this independent NOWAIT exclusive lock fail, rather than hang the test.
		err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			var name string
			return tx.QueryRow(ctx, `select name from leader where name=$1 for update nowait`, e.name).Scan(&name)
		})
		if err != nil {
			t.Errorf("network request while a guarded transaction holds its lock: %v", err)
		}
	})
	e.poll()
}

func TestPagesFailBeforeCursorAnd304KeepsNextLink(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	e.replies(IssueComment)
	n := e.f.AddIssue(e.repo, "issue")
	at := time.Now().UTC().Truncate(time.Second)
	var comments []fake.Comment
	for i := range 105 {
		comments = append(comments, comment(int64(1000+i), at))
	}
	e.comments(n, comments...)
	e.f.FailReadOnce("/repos/"+e.repo+"/issues/comments?direction=asc&page=2&per_page=100&sort=updated", 500)
	if err := e.p.Poll(context.Background()); err == nil {
		t.Fatal("expected page 2 failure")
	}
	e.assertSeedCursor("comments")
	e.count(0, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	e.f.OmitLinkOn304()
	e.poll()
	e.poll()
	e.poll()
	e.count(105, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
	// Rebuild uses the exact first-poll URLs; 304s must still traverse every page.
	e.exec(`delete from inbox where source_id like $1 || ':%'`, e.repo)
	e.p.rebuilt = nil
	e.poll()
	e.count(105, `select count(*) from inbox where source_id like $1 || ':%'`, e.repo)
}

func TestRunPollsImmediatelyAndCancels(t *testing.T) {
	e := newEnv(t)
	e.f.AddIssue(e.repo, "issue")
	ctx, cancel := context.WithCancel(context.Background())
	e.p.Config.Interval = 10 * time.Millisecond
	var reads atomic.Int32
	e.f.BeforeRead(func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/issues") && reads.Add(1) == 2 {
			cancel()
		}
	})
	if err := e.p.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if reads.Load() < 2 {
		t.Fatal("did not poll twice")
	}
}

func TestLeaseLostDuringRead(t *testing.T) {
	e := newEnv(t)
	e.f.AddIssue(e.repo, "issue")
	var released atomic.Bool
	e.f.BeforeRead(func(*http.Request) {
		if released.CompareAndSwap(false, true) {
			if err := e.p.Leader.Release(context.Background()); err != nil {
				t.Error(err)
			}
		}
	})
	if err := e.p.Poll(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("got %v", err)
	}
	e.count(0, `select count(*) from issues where repo=$1`, e.repo)
	e.count(0, `select count(*) from cursors where repo=$1`, e.repo)
	e.f.BeforeRead(nil)
	if ok, err := e.p.Leader.TryAcquire(context.Background()); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	e.poll()
	e.count(1, `select count(*) from issues where repo=$1`, e.repo)
}

func TestWatchedRepositoriesKeepSeparateCursorsAndEvents(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	other := newEnv(t) // its cleanup owns the second repository's database keys
	e.f.AddRepo(other.repo)
	e.seedCursor(other.repo, "comments")
	e.seedCursor(other.repo, "pulls")
	e.p.Config.Repositories = append(e.p.Config.Repositories, github.Repo(other.repo))
	e.replies(IssueComment)
	at := time.Now()
	for _, repo := range []string{e.repo, other.repo} {
		n := e.f.AddIssue(repo, "issue")
		e.f.EditIssue(repo, n, func(is *fake.Issue) { is.Comments = []fake.Comment{comment(10, at)} })
	}
	e.poll()
	e.poll()
	for _, repo := range []string{e.repo, other.repo} {
		e.count(1, `select count(*) from issues where repo=$1`, repo)
		e.count(1, `select count(*) from inbox where source_id=$1`, repo+":10")
		e.count(3, `select count(*) from cursors where repo=$1`, repo)
	}
}

func TestBoardPositionRejectsOlderSnapshot(t *testing.T) {
	e := newEnv(t)
	a := e.f.AddIssue(e.repo, "first")
	b := e.f.AddIssue(e.repo, "second")
	at := time.Now().UTC().Truncate(time.Second)
	nodeA, nodeB := e.f.Issue(e.repo, a).NodeID, e.f.Issue(e.repo, b).NodeID
	e.f.EditProject("PVT_test", func(p *fake.Project) {
		p.UpdatedAt = at
		p.Items = []*fake.Item{
			{ID: "a", ContentID: nodeA, UpdatedAt: at},
			{ID: "b", ContentID: nodeB, UpdatedAt: at},
		}
	})
	e.poll()
	e.f.EditProject("PVT_test", func(p *fake.Project) {
		p.Items[0], p.Items[1] = p.Items[1], p.Items[0]
		p.UpdatedAt = at.Add(time.Minute)
	})
	e.poll()
	e.count(1, `select count(*) from board_items where board=$1 and item_id='b' and position=0`, e.p.boardKey())
	e.f.EditProject("PVT_test", func(p *fake.Project) { p.Items[0], p.Items[1] = p.Items[1], p.Items[0]; p.UpdatedAt = at })
	e.poll()
	e.count(1, `select count(*) from board_items where board=$1 and item_id='b' and position=0`, e.p.boardKey())
}

func (e *env) seedCursor(repo, stream string) {
	e.exec(`insert into cursors(repo,stream,since) values($1,$2,$3)`, repo, stream, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
}
func (e *env) seedEvents() { e.seedCursor(e.repo, "comments"); e.seedCursor(e.repo, "pulls") }
func (e *env) assertSeedCursor(stream string) {
	e.t.Helper()
	e.count(1, `select count(*) from cursors where repo=$1 and stream=$2 and since='2020-01-01'`, e.repo, stream)
}

// A label the workers' account added is in github_labels and not in labels, also for an issue
// stored before the upgrade (labels and github_labels equal, history never read).
func TestWorkersLabelIsNotTrusted(t *testing.T) {
	e := newEnv(t)
	e.p.Config.WorkerLogin = "worker"
	n := e.f.AddIssue(e.repo, "x")
	old := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.Labels = []string{"urgent"}
		is.LabelEvents = []fake.LabelEvent{{Label: "urgent", Added: true, At: old, Login: "worker"}}
		is.UpdatedAt = old
	})
	e.poll()
	e.count(1, `select count(*) from issues where repo=$1 and labels = array[]::text[] and github_labels = array['urgent'] and labels_read_at is not null`, e.repo)
	// As the migration leaves it.
	e.exec(`update issues set labels = github_labels, labels_read_at = null where repo=$1`, e.repo)
	e.poll()
	e.count(1, `select count(*) from issues where repo=$1 and labels = array[]::text[] and github_labels = array['urgent'] and labels_read_at is not null`, e.repo)
}
