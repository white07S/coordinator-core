package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// The claim tools act for the agent of the token, and refusals come back as tool errors the agent
// can read.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func TestClaimToolsThroughMCP(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	svc := &claims.Service{Store: s, Board: board.IDs{Login: storetest.Name(t), Number: 1, ProjectID: "PVT_x",
		Status: board.Field{ID: "F", Options: map[string]string{"Todo": "a", "In Progress": "b"}}}}
	h := Handler(s, slog.New(slog.NewJSONHandler(ts.logs, nil)), "test", ts.listen, ClaimTools(svc, slog.New(slog.NewJSONHandler(ts.logs, nil))))
	ts.h.Store(&h)
	agent := shortName()
	token, err := IssueToken(context.Background(), s, agent, "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := connect(t, ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range tools.Tools {
		names = append(names, x.Name)
	}
	if got := strings.Join(names, ","); !strings.Contains(got, "claim_next") || !strings.Contains(got, "heartbeat") ||
		!strings.Contains(got, "release") || !strings.Contains(got, "end_session") || !strings.Contains(got, "list_sessions") {
		t.Fatalf("tools: %s", got)
	}
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := call("claim_next", map[string]any{}); !res.IsError {
		t.Error("claim_next without a request id succeeded")
	}
	res := call("claim_next", map[string]any{"request_id": newUUID()}) // fresh: the test database is shared
	if res.IsError {
		t.Fatalf("claim_next: %s", toolErrorText(res))
	}
	var next claims.Next
	b, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(b, &next)
	if next.Claim != nil || next.Reason == "" {
		t.Fatalf("on an empty board: %+v", next)
	}
	if res := call("heartbeat", map[string]any{"claim_id": "6f1d2c3a-0b4e-4c5d-9e8f-7a6b5c4d3e2f", "fence": 1}); !res.IsError {
		t.Error("a heartbeat for no claim succeeded")
	}
	found := false
	for _, r := range ts.logs.records(t) {
		found = found || (r["method"] == "tools/call" && r["tool"] == "heartbeat" && r["agent"] == agent && r["tool_error"] != nil)
	}
	if !found {
		t.Error("the refused heartbeat is not logged with its agent and error")
	}
}
