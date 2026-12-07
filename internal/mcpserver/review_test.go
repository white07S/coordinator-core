package mcpserver

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// The review endpoint has one tool, submit_review, and takes only a running review's own
// token: an agent's token, an unknown one, or the token of a review no longer running is refused.
// Its findings answer shows the pull request's description.
func TestReviewEndpoint(t *testing.T) {
	s := storetest.OpenSchema(t, "test_mcp_review")
	repo, agent := "t/"+shortName(), shortName()
	exec(t, s, `insert into agents (name, provider, token_hash) values ($1, 'claude', $2)`, agent, hashToken("agent-token"))
	var claim string
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `insert into claims (repo, issue, agent, state) values ($1, 7, $2, 'review') returning id::text`,
			repo, agent).Scan(&claim)
	}); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte("review-token"))
	exec(t, s, `insert into sessions (agent, provider, started_by, state) values ($1, 'claude', 'dispatcher', 'running')`, agent)
	exec(t, s, `insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, token_hash, pr_body, session_id)
		values ($1, 8, 7, $2::uuid, 'abc', 'main', 'claude', 'codex', 'running', $3, 'THE DESCRIPTION',
		(select id from sessions where agent = $4 limit 1))`, repo, claim, h[:], agent)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = ReviewHandler(s, slog.New(slog.NewTextHandler(&logSink{}, nil)), "test", srv.Listener.Addr().String(), nil)
	srv.Start()
	t.Cleanup(srv.Close)
	dial := func(token string) (*mcp.ClientSession, error) {
		c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
		return c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/review",
			HTTPClient: &http.Client{Transport: bearer{token}}, MaxRetries: -1}, nil)
	}
	for _, bad := range []string{"", "agent-token", "nope"} {
		if cs, err := dial(bad); err == nil {
			cs.Close()
			t.Fatalf("token %q accepted", bad)
		}
	}
	cs, err := dial("review-token")
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "submit_review" {
		t.Fatalf("tools %+v %v", tools, err)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "submit_review",
		Arguments: map[string]any{"verdict": "maybe"}})
	if err != nil || !res.IsError {
		t.Fatalf("a bad verdict: %+v %v", res, err)
	}
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "submit_review",
		Arguments: map[string]any{"stage": "review", "verdict": "clean", "checked": "go test ./...: ok  \tgithub.com/x/y\t0.1s", "findings": []any{}, "skipped": []any{}}})
	if err != nil || res.IsError || !strings.Contains(mustText(res), "THE DESCRIPTION") {
		t.Fatalf("review: %+v %v", res, err)
	}
	if res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "submit_review",
		Arguments: map[string]any{"stage": "notes", "notes": []any{}}}); err != nil || res.IsError {
		t.Fatalf("notes: %+v %v", res, err)
	}
	// An arbiter's token reaches submit_arbitration alone.
	h2 := sha256.Sum256([]byte("arbiter-token"))
	exec(t, s, `insert into review_findings (repo, pull, n, review_id, round, severity, file, claim, proof_kind, proof, fingerprint)
		select $1, 8, 1, id, 1, 'blocking', 'a.go', 'x', 'rule', 'r', 'fp' from reviews where repo = $1`, repo)
	exec(t, s, `insert into reviews (kind, repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, token_hash, finding_id)
		select 'arbiter', $1, 8, 7, $2::uuid, 'abc', 'main', 'claude', 'codex', 'running', $3, id from review_findings where repo = $1`, repo, claim, h2[:])
	exec(t, s, `update reviews set session_id = (select id from sessions where agent = $2 limit 1) where repo = $1 and kind = 'arbiter'`, repo, agent)
	as, err := dial("arbiter-token")
	if err != nil {
		t.Fatal(err)
	}
	defer as.Close()
	if tools, err := as.ListTools(context.Background(), nil); err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "submit_arbitration" {
		t.Fatalf("arbiter tools %+v %v", tools, err)
	}
	// A verifier's token reaches submit_verification alone.
	h3 := sha256.Sum256([]byte("verify-token"))
	exec(t, s, `insert into reviews (kind, repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, token_hash, finding_id, session_id)
		select 'verify', repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, 'running', $2, finding_id, session_id
		  from reviews where repo = $1 and kind = 'arbiter'`, repo, h3[:])
	vs, err := dial("verify-token")
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()
	if tools, err := vs.ListTools(context.Background(), nil); err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "submit_verification" {
		t.Fatalf("verifier tools %+v %v", tools, err)
	}
	if cs2, err := dial("review-token"); err == nil {
		cs2.Close()
		t.Fatal("the token works after the review is posted")
	}
}

func mustText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}
