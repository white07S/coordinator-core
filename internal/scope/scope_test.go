package scope

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

type env struct {
	t    *testing.T
	s    *store.Store
	repo string
}

func newEnv(t *testing.T) *env {
	s := storetest.Open(t)
	e := &env{t: t, s: s, repo: "t/" + storetest.Name(t)}
	t.Cleanup(func() { e.exec(`delete from outbox where payload->>'repo' = $1`, e.repo) })
	return e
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

// hold enqueues writes as deployment and marks them held, as the outbox does outside the scope.
func (e *env) hold(deployment string, writes ...outbox.Write) {
	e.t.Helper()
	s := e.s.WithSession(store.Session{Deployment: deployment})
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return outbox.Enqueue(ctx, tx, writes...)
	}); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`update outbox set state = 'held' where payload->>'repo' = $1 and state = 'pending'`, e.repo)
}

// The report lists the deployment's held writes, by issue, in words; another deployment's are not
// its business.
func TestWouldWrite(t *testing.T) {
	e := newEnv(t)
	e.hold("test",
		outbox.Write{Repo: e.repo, Issue: 7, Payload: outbox.Label{Name: "blocked", Present: true}},
		outbox.Write{Repo: e.repo, Issue: 7, Key: "t:c", Payload: outbox.Comment{Body: "Unblocked by #3\nmore"}},
		outbox.Write{Repo: e.repo, OrderKey: e.repo + ":new", Key: "t:i", Payload: outbox.CreateIssue{Title: "A task"}},
	)
	e.hold("main", outbox.Write{Repo: e.repo, Issue: 8, Key: "t:other", Payload: outbox.Comment{Body: "not ours"}})
	held, err := WouldWrite(context.Background(), e.s, e.repo)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	Print(&out, held)
	for _, want := range []string{e.repo, "new issues", `create issue "A task"`, "#7", "add label blocked", "comment: Unblocked by #3", "3 held writes"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "not ours") || strings.Contains(out.String(), "more") {
		t.Errorf("report shows another deployment's write or a comment's second line:\n%s", out.String())
	}
	out.Reset()
	Print(&out, nil)
	if !strings.Contains(out.String(), "nothing held") {
		t.Errorf("empty report: %q", out.String())
	}
}

// A label group's write names the label itself; an empty value clears the group.
func TestDescribeLabelGroup(t *testing.T) {
	if got := describe(outbox.KindLabelGroup, []byte(`{"prefix":"owner:","value":"owner:codex"}`)); got != "label owner:codex (the only owner:… label)" {
		t.Errorf("got %q", got)
	}
	if got := describe(outbox.KindLabelGroup, []byte(`{"prefix":"owner:","value":""}`)); got != "remove every label owner:…" {
		t.Errorf("got %q", got)
	}
}

// A link's other issue is named, its id an integer.
func TestDescribeLink(t *testing.T) {
	if got := describe(outbox.KindBlockedBy, []byte(`{"blocker_id": 3456789012}`)); got != "link: blocked by issue id 3456789012" {
		t.Errorf("got %q", got)
	}
}
