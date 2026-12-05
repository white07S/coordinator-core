package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

func TestSubmitTaskRetryLostCreationReply(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	name := shortName()
	repo := "t/" + name
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := db.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	token, err := IssueToken(ctx, db, name, "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	f := fake.New()
	t.Cleanup(f.Close)
	f.AddRepo(repo)
	field := func(n string, values ...string) board.Field {
		options := map[string]string{}
		for _, v := range values {
			options[v] = fake.OptionID(n, v)
		}
		return board.Field{ID: fake.FieldID(n), Options: options}
	}
	ids := board.IDs{ProjectID: "P", ProjectName: "Coordinator", Project: field("Project", "Coordinator"), Status: field("Status", "Backlog", "Todo"), Size: field("Size", "S", "M", "L")}
	service, err := intake.New(db, []string{repo}, ids)
	if err != nil {
		t.Fatal(err)
	}
	service.Wait = 0
	ts := serve(t, db)
	ts.tools = []func(*mcp.Server){IntakeTools(service, slog.Default()), ClaimTools(&claims.Service{Store: db, Board: ids}, slog.Default())}
	ts.restart()
	client, err := connect(t, ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found, claimsFound := false, false
	for _, tool := range tools.Tools {
		if tool.Name == "claim_next" {
			claimsFound = true
		}
		if tool.Name == "submit_task" {
			found = true
		}
	}
	if !found || !claimsFound {
		t.Fatal("submit_task not registered")
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	task := intake.Task{RequestID: id, Repository: repo, Title: "MCP intake", Goal: "Works", Context: "Test", DoneWhen: "- [ ] Works", NotInScope: "Duplicates", BlockedBy: "none", Type: "chore", Size: "S", Who: "agents may take it"}
	t.Cleanup(func() {
		exec(`delete from intake_edges where request_id in(select request_id from intake where repo=$1)`, repo)
		exec(`delete from intake where repo=$1`, repo)
		exec(`delete from requests where agent=$1`, name)
		exec(`delete from outbox where payload->>'repo'=$1`, repo)
		exec(`delete from leader where name=$1`, name)
		exec(`delete from agents where name=$1`, name)
	})
	call := func() *mcp.CallToolResult {
		t.Helper()
		r, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "submit_task", Arguments: task})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	decode := func(r *mcp.CallToolResult) intake.Result {
		t.Helper()
		if r.IsError {
			t.Fatalf("tool refused: %v", r.Content)
		}
		data, err := json.Marshal(r.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var result intake.Result
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	r := decode(call())
	if r.Status != "accepted_pending" || r.RequestID != id {
		t.Fatal(r)
	}
	if again := decode(call()); again != r {
		t.Fatalf("pending retry changed: %+v", again)
	}
	exec(`insert into leader(name) values($1)`, name)
	lease := leader.New(db, name, time.Minute)
	if ok, err := lease.TryAcquire(ctx); err != nil || !ok {
		t.Fatalf("leader %v %v", ok, err)
	}
	worker := &outbox.Worker{Store: db, GitHub: github.New("test", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond}), Leader: lease, Settle: time.Millisecond, Scopes: []string{"intake:" + id}}
	f.DropNextReplies(1)
	if did, err := worker.DeliverOne(ctx); err != nil || !did {
		t.Fatalf("delivery %v %v", did, err)
	}
	// A fresh MCP handler sees the same request while the successful GitHub write is unknown.
	ts.restart()
	if again := decode(call()); again.Status != "accepted_pending" {
		t.Fatal(again)
	}
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		if _, err := worker.DeliverOne(ctx); err != nil {
			t.Fatal(err)
		}
		r = decode(call())
		if r.Status == "created" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r.Status != "created" || r.Number == 0 {
		t.Fatal(r)
	}
	for range 3 {
		if again := decode(call()); again != r {
			t.Fatalf("created retry changed: %+v", again)
		}
	}
	creates := 0
	for _, effect := range f.Effects() {
		if effect.Kind == "issue" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("%d issues created", creates)
	}
	// Refusals reach the user as tool errors with the package's precise reason.
	task.RequestID = strings.Repeat("a", 8) + id[8:]
	task.DoneWhen = "No checkbox"
	refused := call()
	if !refused.IsError || !strings.Contains(toolErrorText(refused), "checkbox") {
		t.Fatalf("refusal: %+v", refused)
	}
}
