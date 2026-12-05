package poller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
)

// Observe updates to an already-handled ID without executing its command twice, and
// roll back progress together with command failure. The sweep's flow tests exercise
// the complete HTTP poller path (including baselines, markers and branch matching).
func TestProgressSharesHandlerTransactionAndAdvancesRevisions(t *testing.T) {
	e := newEnv(t)
	e.exec(`insert into agents(name,provider,token_hash) values($1,'codex',$2)`, e.name, []byte(e.name))
	e.exec(`insert into claims(repo,issue,agent,state,branch,lease_until,last_activity_at)
		values($1,1,$2,'working','1-work',now()+interval '1 hour',now()-interval '2 days')`, e.repo, e.name)
	t.Cleanup(func() {
		e.exec(`delete from claims where repo=$1`, e.repo)
		e.exec(`delete from agents where name=$1`, e.name)
	})
	var original time.Time
	e.query(&original, `select last_activity_at from claims where repo=$1`, e.repo)
	at := time.Now().UTC().Truncate(time.Second)
	boom := errors.New("handler failed")
	e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { return boom })
	ev := Event{Kind: IssueComment, SourceID: e.repo + ":1", Repo: github.Repo(e.repo), Number: 1,
		Comment: &github.Comment{ID: 1, Body: "progress", UpdatedAt: at}}
	if err := e.p.handle(context.Background(), ev, false); !errors.Is(err, boom) {
		t.Fatalf("error=%v", err)
	}
	var got time.Time
	e.query(&got, `select last_activity_at from claims where repo=$1`, e.repo)
	if !got.Equal(original) {
		t.Fatal("failed command committed progress")
	}
	e.count(0, `select count(*) from inbox where source_id=$1`, ev.SourceID)
	calls := 0
	e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	for _, revision := range []time.Time{at, at.Add(time.Minute), at} {
		ev.Comment.UpdatedAt = revision
		if err := e.p.handle(context.Background(), ev, false); err != nil {
			t.Fatal(err)
		}
	}
	e.query(&got, `select last_activity_at from claims where repo=$1`, e.repo)
	if !got.Equal(at.Add(time.Minute)) || calls != 1 {
		t.Fatalf("progress=%v calls=%d", got, calls)
	}
}
