package releasesweep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

type world struct {
	t          *testing.T
	db         *store.Store
	f          *fake.GitHub
	s          *Sweep
	repo, name string
}

type held struct {
	id, sid, branch string
	issue           int
	fence           int64
}

func newWorld(t *testing.T) *world {
	t.Helper()
	name := storetest.Name(t)
	w := &world{t: t, db: storetest.Open(t), f: fake.New(), repo: "t/" + name, name: name}
	t.Cleanup(w.f.Close)
	w.f.AddRepo(w.repo)
	w.f.AddProject("PVT_test", name, 1, map[string][]string{"Status": {"Todo", "In Progress"}})
	w.exec(`insert into agents(name,provider,token_hash) values($1,'codex',$2)`, name, []byte(name))
	w.exec(`insert into leader(name) values($1)`, name)
	lease := leader.New(w.db, name, 5*time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); !ok || err != nil {
		t.Fatalf("leader %v %v", ok, err)
	}
	w.s = &Sweep{Claims: &claims.Service{Store: w.db, Board: board.IDs{Login: name, Number: 1, ProjectID: "PVT_test",
		Status: board.Field{ID: fake.FieldID("Status"), Options: map[string]string{"Todo": fake.OptionID("Status", "Todo")}}}},
		GitHub: github.New("test", github.Options{BaseURL: w.f.URL(), WriteSpacing: time.Millisecond}),
		Leader: lease, Repositories: []github.Repo{github.Repo(w.repo)}}
	t.Cleanup(func() {
		w.f.BeforeRead(nil)
		for _, table := range []string{"claims", "issues", "pull_requests", "dependencies", "issue_state", "field_writes", "audit_log"} {
			w.exec(`delete from `+table+` where repo=$1`, w.repo)
		}
		w.exec(`delete from outbox where order_key like $1 || '#%'`, w.repo)
		w.exec(`delete from inbox where source_id like $1 || ':%'`, w.repo)
		w.exec(`delete from cursors where repo=$1 or repo=$2`, w.repo, name+"/1")
		w.exec(`delete from board_items where board=$1`, name+"/1")
		w.exec(`delete from requests where agent=$1`, name)
		w.exec(`delete from sessions where agent=$1`, name)
		w.exec(`delete from agents where name=$1`, name)
		w.exec(`delete from leader where name=$1`, name)
	})
	w.poll()
	return w
}

func (w *world) tx(fn func(context.Context, pgx.Tx) error) {
	w.t.Helper()
	if err := w.db.InTx(context.Background(), pgx.ReadCommitted, fn); err != nil {
		w.t.Fatal(err)
	}
}
func (w *world) exec(q string, args ...any) {
	w.t.Helper()
	w.tx(func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err })
}
func (w *world) query(dest any, q string, args ...any) {
	w.t.Helper()
	w.tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(dest) })
}
func (w *world) count(want int, q string, args ...any) {
	w.t.Helper()
	var n int
	w.query(&n, q, args...)
	if n != want {
		w.t.Fatalf("got %d want %d: %s", n, want, q)
	}
}
func (w *world) claim() held {
	w.t.Helper()
	c := held{issue: w.f.AddIssue(w.repo, "work", "owner:"+w.name)}
	c.branch = fmt.Sprintf("%d-work", c.issue)
	is, _, err := w.s.GitHub.GetIssue(context.Background(), github.Repo(w.repo), c.issue)
	if err != nil {
		w.t.Fatal(err)
	}
	w.exec(`insert into issues(repo,number,database_id,node_id,title,body,state,labels,is_pr,created_at,updated_at)
		values($1,$2,$3,$4,'work','','open',$5,false,now(),now())`, w.repo, c.issue, is.ID, is.NodeID, []string{"owner:" + w.name})
	w.query(&c.sid, `insert into sessions(agent,provider,started_by,state,repo,issue,last_seen_at)
		values($1,'codex','owner','running',$2,$3,now()) returning id::text`, w.name, w.repo, c.issue)
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `insert into claims(repo,issue,agent,session_id,state,branch,lease_until,opened_at,last_activity_at)
			values($1,$2,$3,$4,'working',$5,now()+interval '15 minutes',now()-interval '26 hours',now()-interval '25 hours')
			returning id::text,fence`, w.repo, c.issue, w.name, c.sid, c.branch).Scan(&c.id, &c.fence)
	})
	return c
}
func (w *world) sweep() {
	w.t.Helper()
	if err := w.s.Sweep(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}
func (w *world) closed(c held, reason, state, comment string) {
	w.t.Helper()
	w.count(1, `select count(*) from claims where id=$1 and closed_at is not null and close_reason=$2 and lease_until is null`, c.id, reason)
	w.count(1, `select count(*) from sessions where id=$1 and state=$2 and ended_at is not null and repo is null and issue is null`, c.sid, state)
	// The give-back of a working claim: owner label off, Status Todo, the comment. No
	// changes-requested removal: that goes only when a claim in review ends.
	w.count(3, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", w.repo, c.issue))
	w.count(0, `select count(*) from outbox where order_key=$1 and payload->'args'->>'name'='changes-requested'`, fmt.Sprintf("%s#%d", w.repo, c.issue))
	w.count(1, `select count(*) from outbox where idem_key=$1 and payload->'args'->>'body'=$2`, "claim:"+c.id+":"+reason, comment)
	w.count(1, `select count(*) from outbox where order_key=$1 and kind='label' and payload->'args'->>'name'=$2
		and payload->'args'->>'present'='false'`, fmt.Sprintf("%s#%d", w.repo, c.issue), "owner:"+w.name)
	w.count(1, `select count(*) from outbox where order_key=$1 and kind='board_field' and payload->'args'->>'option_name'='Todo'`, fmt.Sprintf("%s#%d", w.repo, c.issue))
}
func (w *world) open(c held) {
	w.t.Helper()
	w.count(1, `select count(*) from claims where id=$1 and closed_at is null`, c.id)
	w.count(0, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", w.repo, c.issue))
}
func (w *world) poll() {
	w.t.Helper()
	p := &poller.Poller{Store: w.db, GitHub: w.s.GitHub, Leader: w.s.Leader,
		Config: poller.Config{Repositories: w.s.Repositories, BoardLogin: w.name, BoardNumber: 1}}
	if err := p.Poll(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func TestExpiredAndDeadSessionsReleased(t *testing.T) {
	for _, reason := range []string{"expired", "dead"} {
		t.Run(reason, func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			// Recent progress never rescues a dead session or an expired lease.
			w.f.SetBranchCommit(w.repo, c.branch, time.Now())
			comment := "The session died; released"
			if reason == "expired" {
				w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
				comment = "The session stopped sending heartbeats; released"
			} else {
				w.exec(`update sessions set state='dead',ended_at=now() where id=$1`, c.sid)
			}
			w.sweep()
			w.sweep()
			w.closed(c, reason, "dead", comment)
		})
	}
}

func TestHeartbeatsDoNotPreventStalledRelease(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	for range 3 {
		if _, err := w.s.Claims.Heartbeat(context.Background(), w.name, c.id, c.fence); err != nil {
			t.Fatal(err)
		}
	}
	w.sweep()
	w.closed(c, "stalled", "ended", "Stalled for 24 h, released")
}

func TestProgressPreventsStalledRelease(t *testing.T) {
	for _, kind := range []string{"commit", "comment", "pr-conversation"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			at := time.Now().UTC().Truncate(time.Second)
			switch kind {
			case "commit":
				w.f.SetBranchCommit(w.repo, c.branch, at)
			case "comment":
				w.f.EditIssue(w.repo, c.issue, func(is *fake.Issue) {
					is.Comments = []fake.Comment{{ID: 123, Body: "Progress", CreatedAt: at, UpdatedAt: at}}
				})
			default:
				n := w.f.AddIssue(w.repo, "PR")
				w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
					is.IsPR = true
					is.HeadRef, is.HeadRepo = c.branch, w.repo
					is.UpdatedAt = at
					is.Comments = []fake.Comment{{ID: 123, Body: "PR progress", CreatedAt: at, UpdatedAt: at}}
				})
			}
			w.poll()
			w.sweep()
			w.open(c)
			var got time.Time
			w.query(&got, `select last_activity_at from claims where id=$1`, c.id)
			if !got.Equal(at) {
				t.Fatalf("progress=%v want %v", got, at)
			}
		})
	}
}

func TestNonProgressDoesNotExtendClaim(t *testing.T) {
	for _, kind := range []string{"coordinator-comment", "coordinator-pr-comment", "pr-metadata", "review", "other-branch", "fork-pr", "deleted-branch", "old-commit", "old-comment", "old-pull"} {
		t.Run(kind, func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			at := time.Now().UTC().Truncate(time.Second)
			switch kind {
			case "old-commit":
				w.f.SetBranchCommit(w.repo, c.branch, at.Add(-48*time.Hour))
			case "deleted-branch":
				// The tip was seen; then the branch is deleted (the tip becomes empty): not work.
				w.f.SetBranchCommit(w.repo, c.branch, at.Add(-48*time.Hour))
				w.exec(`update claims set last_activity_at=now() where id=$1`, c.id)
				w.sweep()
				w.open(c)
				w.count(1, `select count(*) from claims where id=$1 and branch_tip_sha is not null and branch_tip_sha <> ''`, c.id)
				w.exec(`update claims set last_activity_at=now()-interval '25 hours' where id=$1`, c.id)
				w.f.DeleteBranch(w.repo, c.branch)
			case "fork-pr":
				// A fork's PR whose branch has the claim's name, with a comment: not the claim's work.
				n := w.f.AddIssue(w.repo, "PR")
				w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
					is.IsPR = true
					is.HeadRef, is.HeadRepo = c.branch, "someone/fork"
					is.UpdatedAt = at
					is.Comments = []fake.Comment{{ID: 1, Body: "fork progress", CreatedAt: at, UpdatedAt: at}}
				})
			case "coordinator-comment", "old-comment":
				body := "progress"
				if kind == "coordinator-comment" {
					body += "\n" + outbox.Marker("own")
				} else {
					at = at.Add(-48 * time.Hour)
				}
				w.f.EditIssue(w.repo, c.issue, func(is *fake.Issue) { is.Comments = []fake.Comment{{ID: 1, Body: body, CreatedAt: at, UpdatedAt: at}} })
			default:
				n := w.f.AddIssue(w.repo, "PR")
				w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
					is.IsPR = true
					is.HeadRef = "another-branch"
					is.UpdatedAt = at
					if kind != "other-branch" {
						is.HeadRef = c.branch
					}
					if kind == "review" {
						is.Reviews = []fake.Review{{ID: 123, State: "COMMENTED", SubmittedAt: at, UpdatedAt: at}}
					}
					if kind == "old-pull" {
						is.HeadRef = c.branch
						is.UpdatedAt = at.Add(-48 * time.Hour)
					}
					if kind == "coordinator-pr-comment" {
						is.Comments = []fake.Comment{{ID: 1, Body: "PR comment\n" + outbox.Marker("own-pr"), CreatedAt: at, UpdatedAt: at}}
					}
				})
			}
			w.poll()
			w.sweep()
			w.closed(c, "stalled", "ended", "Stalled for 24 h, released")
		})
	}
}

func TestReviewClaimIsNeverSwept(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update claims set state='review',lease_until=null where id=$1`, c.id)
	w.exec(`update sessions set state='dead',ended_at=now() where id=$1`, c.sid)
	var reads atomic.Int32
	w.f.BeforeRead(func(*http.Request) { reads.Add(1) })
	w.sweep()
	w.open(c)
	if reads.Load() != 0 {
		t.Fatal("read a review claim's branch")
	}
}

func TestExpiredLeaseReleasedOnce(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
	const n = 8
	var ready sync.WaitGroup
	ready.Add(n)
	w.f.BeforeRead(func(*http.Request) { ready.Done(); ready.Wait() })
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other := *w.s
			other.GitHub = github.New("test", github.Options{BaseURL: w.f.URL()})
			if err := other.Sweep(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	w.f.BeforeRead(nil)
	w.sweep()
	w.closed(c, "expired", "dead", "The session stopped sending heartbeats; released")
}

func TestSessionReleasesWhileSweepReads(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	var requestID string
	w.query(&requestID, `select gen_random_uuid()::text`)
	w.f.BeforeRead(func(*http.Request) {
		if err := w.s.Claims.Release(context.Background(), w.name, c.id, c.fence, requestID, "done"); err != nil {
			t.Error(err)
		}
	})
	w.sweep()
	w.f.BeforeRead(nil)
	w.sweep()
	w.count(1, `select count(*) from claims where id=$1 and close_reason='released'`, c.id)
	w.count(3, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", w.repo, c.issue)) // a working claim's give-back
	w.count(1, `select count(*) from sessions where id=$1 and state='running'`, c.sid)
}

func TestSweepRechecksChangesDuringRead(t *testing.T) {
	for _, change := range []string{"heartbeat", "progress", "review", "branch"} {
		t.Run(change, func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			if change == "heartbeat" {
				w.exec(`update claims set last_activity_at=now(),lease_until=now()+interval '1 second' where id=$1`, c.id)
			}
			w.f.BeforeRead(func(*http.Request) {
				switch change {
				case "heartbeat":
					if _, err := w.s.Claims.Heartbeat(context.Background(), w.name, c.id, c.fence); err != nil {
						t.Error(err)
					}
					// The lease seen before the network read must have expired by
					// decision time; only the renewed value can keep this claim.
					time.Sleep(1100 * time.Millisecond)
				case "progress":
					w.exec(`update claims set last_activity_at=now() where id=$1`, c.id)
				case "review":
					w.exec(`update claims set state='review',lease_until=null where id=$1`, c.id)
				case "branch":
					w.exec(`update claims set branch='new-branch' where id=$1`, c.id)
				}
			})
			w.sweep()
			w.open(c)
		})
	}
}

func TestSweepNoNetworkInTransactionAndLeaderFence(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	var reads atomic.Int32
	w.f.BeforeRead(func(*http.Request) {
		reads.Add(1)
		err := w.db.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			var name string
			return tx.QueryRow(ctx, `select name from leader where name=$1 for update nowait`, w.name).Scan(&name)
		})
		if err != nil {
			t.Errorf("network inside guarded transaction: %v", err)
		}
		// Simulate the lease passing to a new instance while the old one reads.
		w.exec(`update leader set fence=fence+1 where name=$1`, w.name)
	})
	if err := w.s.Sweep(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("lost leader: %v", err)
	}
	w.open(c)
	if err := w.s.Sweep(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("nonleader: %v", err)
	}
	if reads.Load() != 1 {
		t.Fatalf("nonleader read; reads=%d", reads.Load())
	}
}

func TestBranchFailureDefersOnlyStalledRelease(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			if expired {
				w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
			}
			w.f.FailReadOnce("/repos/"+w.repo+"/branches/"+c.branch, http.StatusInternalServerError)
			if err := w.s.Sweep(context.Background()); err == nil {
				t.Fatal("read failure hidden")
			}
			if expired {
				w.closed(c, "expired", "dead", "The session stopped sending heartbeats; released")
			} else {
				w.open(c)
			}
		})
	}
}

func TestStallConfigurationAndClockSkew(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.s.StallAfter = 2 * time.Hour
	w.exec(`update claims set last_activity_at=now()-interval '2 hours 2 minutes' where id=$1`, c.id)
	w.sweep()
	w.open(c)
	w.exec(`update claims set last_activity_at=now()-interval '2 hours 6 minutes' where id=$1`, c.id)
	w.sweep()
	w.closed(c, "stalled", "ended", "Stalled for 2 h, released")
}

func TestUnchangedCommitDoesNotKeepClaimAlive(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	at := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	w.f.SetBranchCommit(w.repo, c.branch, at)
	w.sweep()
	w.open(c)
	// Same cached body; reducing the configured window models crossing the stall threshold.
	w.s.StallAfter = time.Hour
	w.sweep()
	w.closed(c, "stalled", "ended", "Stalled for 1 h, released")
	if w.f.NotModified() != 1 {
		t.Fatalf("conditional branch reads=%d", w.f.NotModified())
	}
}

func TestReleaseWritesReachGitHubOnce(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.sweep()
	w.sweep()
	worker := &outbox.Worker{Store: w.db, GitHub: w.s.GitHub, Leader: w.s.Leader, Scopes: []string{w.repo + "#"}}
	for range 5 {
		did, err := worker.DeliverOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	is, _, err := w.s.GitHub.GetIssue(context.Background(), github.Repo(w.repo), c.issue)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(is.Labels, "owner:"+w.name) {
		t.Fatal("owner label remains")
	}
	items, err := w.s.GitHub.BoardItems(context.Background(), w.name, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Fields["Status"].Name != "Todo" {
		t.Fatalf("board=%+v", items)
	}
	cs, err := w.s.GitHub.ListIssueComments(context.Background(), github.Repo(w.repo), c.issue, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || !strings.Contains(cs[0].Body, "Stalled for 24 h, released") {
		t.Fatalf("comments=%+v", cs)
	}
}

func TestFutureCommitCannotKeepClaimAlive(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.f.SetBranchTip(w.repo, c.branch, "future-tip", time.Now().Add(365*24*time.Hour))
	w.sweep()
	w.open(c)
	w.count(1, `select count(*) from claims where id=$1 and branch_tip_sha='future-tip'
  and last_activity_at between now() and now()+interval '5 minutes'`, c.id)
	// Advance the stored age to model reaching the deadline, leaving the same tip cached.
	w.exec(`update claims set last_activity_at=now()-interval '25 hours' where id=$1`, c.id)
	w.sweep()
	w.closed(c, "stalled", "ended", "Stalled for 24 h, released")
}

func TestChangedTipCountsLatePush(t *testing.T) {
	for _, initial := range []string{"existing-tip", "missing-branch"} {
		t.Run(initial, func(t *testing.T) {
			w := newWorld(t)
			c := w.claim()
			old := time.Now().Add(-48 * time.Hour)
			w.exec(`update claims set last_activity_at=now() where id=$1`, c.id)
			if initial == "existing-tip" {
				w.f.SetBranchTip(w.repo, c.branch, "first", old)
			}
			w.sweep()
			w.open(c)
			w.exec(`update claims set last_activity_at=now()-interval '25 hours' where id=$1`, c.id)
			// The date is unchanged: identity alone proves a new push between observations.
			w.f.SetBranchTip(w.repo, c.branch, "second", old)
			w.sweep()
			w.open(c)
			w.count(1, `select count(*) from claims where id=$1 and branch_tip_sha='second'
    and last_activity_at > now()-interval '1 minute'`, c.id)
		})
	}
}

func TestStalledReleaseRequiresFreshPoll(t *testing.T) {
	for _, stream := range []string{"issues", "comments", "pulls"} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%v", stream, missing), func(t *testing.T) {
				w := newWorld(t)
				c := w.claim()
				w.s.PollInterval = 3 * time.Minute
				if missing {
					w.exec(`delete from cursors where repo=$1 and stream=$2`, w.repo, stream)
				} else {
					w.exec(`update cursors set updated_at=now()-interval '7 minutes' where repo=$1 and stream=$2`, w.repo, stream)
				}
				w.sweep()
				w.open(c)
				w.exec(`insert into cursors(repo,stream,updated_at) values($1,$2,now()-interval '5 minutes')
     on conflict(repo,stream) do update set updated_at=excluded.updated_at`, w.repo, stream)
				w.sweep()
				w.closed(c, "stalled", "ended", "Stalled for 24 h, released")
			})
		}
	}
}

func TestFailedCommentPollDefersStall(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update cursors set updated_at=now()-interval '2 minutes' where repo=$1`, w.repo)
	at := time.Now().UTC().Truncate(time.Second)
	w.f.EditIssue(w.repo, c.issue, func(is *fake.Issue) {
		is.Comments = []fake.Comment{{ID: 1, Body: "progress", CreatedAt: at, UpdatedAt: at}}
	})
	w.f.FailReadOnce("/repos/"+w.repo+"/issues/comments?direction=asc&per_page=100&sort=updated", http.StatusInternalServerError)
	p := &poller.Poller{Store: w.db, GitHub: w.s.GitHub, Leader: w.s.Leader,
		Config: poller.Config{Repositories: w.s.Repositories, BoardLogin: w.name, BoardNumber: 1}}
	if err := p.Poll(context.Background()); err == nil {
		t.Fatal("expected comment poll failure")
	}
	w.sweep()
	w.open(c)
	w.poll()
	w.sweep()
	w.open(c)
	w.count(1, `select count(*) from claims where id=$1 and last_activity_at=$2`, c.id, at)
}

func TestExpiredDeadSessionKeepsDispatcherReason(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update sessions set state='dead',end_reason='process-exited',ended_at=now()-interval '1 hour' where id=$1`, c.sid)
	var ended time.Time
	w.query(&ended, `select ended_at from sessions where id=$1`, c.sid)
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
	w.sweep()
	w.closed(c, "expired", "dead", "The session stopped sending heartbeats; released")
	w.count(1, `select count(*) from sessions where id=$1 and end_reason='process-exited' and ended_at=$2`, c.sid, ended)
}

func TestFailedSessionWaitsForLease(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update sessions set state='failed',ended_at=now(),end_reason='launch-failed' where id=$1`, c.sid)
	w.exec(`update claims set last_activity_at=now() where id=$1`, c.id)
	w.sweep()
	w.open(c)
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
	w.sweep()
	// The session keeps the dispatcher's verdict: failed, launch-failed.
	w.closed(c, "expired", "failed", "The session stopped sending heartbeats; released")
	w.count(1, `select count(*) from sessions where id=$1 and end_reason='launch-failed'`, c.sid)
}

// DESIGN §6, step 3: just after leadership begins, an expired claim of a dispatcher session that
// still counts as running waits for the runner's report (RunnerWindow); after the window it is
// released as before. Sessions started by hand are not held.
func TestRunnerWindowHoldsDispatchedSessions(t *testing.T) {
	w := newWorld(t)
	w.s.RunnerWindow = time.Minute
	c := w.claim()
	w.f.SetBranchCommit(w.repo, c.branch, time.Now())
	w.exec(`update sessions set started_by='dispatcher' where id=$1`, c.sid)
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, c.id)
	w.s.Epoch(time.Now())
	w.sweep()
	w.open(c)
	w.s.Epoch(time.Now().Add(-2 * time.Minute))
	w.sweep()
	w.closed(c, "expired", "dead", "The session stopped sending heartbeats; released")

	// Started but its start not acknowledged yet (the report lost in the outage): held too.
	unacked := w.claim()
	w.f.SetBranchCommit(w.repo, unacked.branch, time.Now())
	w.exec(`update sessions set started_by='dispatcher', state='starting' where id=$1`, unacked.sid)
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, unacked.id)
	w.s.Epoch(time.Now())
	w.sweep()
	w.open(unacked)

	byHand := w.claim()
	w.f.SetBranchCommit(w.repo, byHand.branch, time.Now())
	w.exec(`update claims set lease_until=now()-interval '1 second' where id=$1`, byHand.id)
	w.s.Epoch(time.Now())
	w.sweep()
	w.closed(byHand, "expired", "dead", "The session stopped sending heartbeats; released")
}

// A claim paused for urgent work is the dispatcher's to keep: neither an expired lease nor
// a long quiet spell releases it.
func TestPausedClaimIsLeftAlone(t *testing.T) {
	w := newWorld(t)
	c := w.claim()
	w.exec(`update claims set paused_at = now(), lease_until = now() - interval '1 minute',
		last_activity_at = now() - interval '3 days' where id = $1`, c.id)
	w.sweep()
	w.open(c)
}
