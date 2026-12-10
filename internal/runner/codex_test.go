package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// daemon is a fake Codex app-server daemon: JSON-RPC over WebSocket, with a notification sent
// before every answer (the real one interleaves them).
type daemon struct {
	mu       sync.Mutex
	calls    []string
	params   map[string]map[string]any
	status   string           // thread/read's status type
	turns    []map[string]any // thread/read's turns
	missing  bool             // thread/read: not found
	failTurn bool             // turn/start fails
	failName bool             // thread/name/set fails
	failNew  bool             // thread/start fails, its error quoting what it was sent
	threads  []map[string]any // thread/list's answer
	archived []map[string]any // thread/list's answer with archived: true
	noRoll   bool             // thread/archive: "no rollout found" (archived by the owner, or gone)
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(data, &msg)
		d.mu.Lock()
		d.calls = append(d.calls, msg.Method)
		d.params[msg.Method] = msg.Params
		var result any = map[string]any{}
		var rerr any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"userAgent": "codex/0.172.0"}
		case "thread/list":
			if msg.Params["archived"] == true {
				result = map[string]any{"data": d.archived}
			} else {
				result = map[string]any{"data": d.threads}
			}
		case "thread/turns/list":
			n := int(msg.Params["limit"].(float64))
			result = map[string]any{"data": d.turns[:min(n, len(d.turns))]}
		case "thread/start":
			if d.failNew {
				rerr = map[string]any{"code": -32602, "message": "invalid config: " + string(data)}
			} else {
				result = map[string]any{"thread": map[string]any{"id": "thread-1"}}
			}
		case "thread/name/set":
			if d.failName {
				rerr = map[string]any{"code": -32000, "message": "name refused"}
			}
		case "thread/archive":
			if d.noRoll {
				rerr = map[string]any{"code": -32600, "message": "no rollout found for thread id thread-1"}
			}
		case "turn/start":
			if d.failTurn {
				rerr = map[string]any{"code": -32000, "message": "model refused"}
			} else {
				result = map[string]any{"turn": map[string]any{"id": "turn-9"}}
			}
		case "turn/interrupt":
		case "thread/loaded/list":
			result = map[string]any{"data": []string{}}
		case "thread/read":
			if d.missing { // the daemon's words for a thread it does not have (0.172)
				rerr = map[string]any{"code": -32600, "message": "thread not loaded: thread-1"}
			} else {
				result = map[string]any{"thread": map[string]any{"id": "thread-1", "status": map[string]any{"type": d.status}}}
			}
		}
		d.mu.Unlock()
		if msg.ID == nil {
			continue // a notification
		}
		note, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "thread/status/changed", "params": map[string]any{}})
		_ = conn.Write(ctx, websocket.MessageText, note)
		// A request of the daemon's own that happens to carry the same id: not the answer.
		req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "method": "item/tool/requestUserInput", "params": map[string]any{}})
		_ = conn.Write(ctx, websocket.MessageText, req)
		answer := map[string]any{"jsonrpc": "2.0", "id": *msg.ID}
		if rerr != nil {
			answer["error"] = rerr
		} else {
			answer["result"] = result
		}
		b, _ := json.Marshal(answer)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			return
		}
	}
}

func codexTool(t *testing.T, d *daemon) *Codex {
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return &Codex{MCPURL: "http://127.0.0.1:8536/mcp",
		MCPToken: func() (string, error) { return "mcp-secret", nil }, GitHubToken: func() (string, error) { return "gh-secret", nil },
		Dial: func(ctx context.Context) (*websocket.Conn, error) {
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			return conn, err
		}}
}

func codexWorkerSpec(t *testing.T) Spec {
	return Spec{SessionID: "33333333-3333-4333-8333-333333333333", Worktree: testWorktree(t, "coordinator-85"),
		Payload: dispatch.Payload{Remote: "coordinator#85", Worktree: "coordinator-85", Model: "gpt-6-astra", Effort: "high", Prompt: "do it"}}
}

// A start: initialize, the thread in the worktree on the model with no approvals, its
// configuration (the coordinator as MCP with the worker's token; the worker's GitHub environment),
// its name for remote control, and the prompt as its first turn with the effort.
func TestCodexStart(t *testing.T) {
	codexSpec := codexWorkerSpec(t)
	d := &daemon{params: map[string]map[string]any{}}
	h, err := codexTool(t, d).Start(context.Background(), codexSpec)
	if err != nil {
		t.Fatal(err)
	}
	if h["thread_id"] != "thread-1" || h["cwd"] != codexSpec.Worktree {
		t.Fatalf("handle %v", h)
	}
	if got := strings.Join(d.calls, ","); got != "initialize,initialized,thread/list,thread/start,thread/name/set,turn/start" {
		t.Fatalf("calls %s", got)
	}
	st := d.params["thread/start"]
	cfg, _ := st["config"].(map[string]any)
	mcp, _ := cfg["mcp_servers.coordinator"].(map[string]any)
	env, _ := cfg["shell_environment_policy.set"].(map[string]any)
	if st["cwd"] != codexSpec.Worktree || st["model"] != "gpt-6-astra" || st["approvalPolicy"] != "never" || st["sandbox"] != "danger-full-access" ||
		mcp["url"] != "http://127.0.0.1:8536/mcp" || !strings.Contains(mustJSON(mcp["http_headers"]), "Bearer mcp-secret") ||
		env["GH_TOKEN"] != "gh-secret" || env["GIT_SSH_COMMAND"] != "false" {
		t.Fatalf("thread/start %v", st)
	}
	if n := d.params["thread/name/set"]; n["name"] != "coordinator#85" || n["threadId"] != "thread-1" {
		t.Fatalf("name %v", n)
	}
	if turn := d.params["turn/start"]; turn["effort"] != "high" || !strings.Contains(mustJSON(turn["input"]), `"text":"do it"`) {
		t.Fatalf("turn %v", turn)
	}
	if l := d.params["thread/list"]; l["cwd"] != codexSpec.Worktree || l["archived"] != false {
		t.Fatalf("list %v", l)
	}
}

// A thread already there under the issue's name is adopted; without its first turn, it gets it.
func TestCodexStartAdopts(t *testing.T) {
	codexSpec := codexWorkerSpec(t)
	d := &daemon{params: map[string]map[string]any{}, threads: []map[string]any{{"id": "other", "name": "coordinator#9"},
		{"id": "dead", "name": "coordinator#85", "status": map[string]any{"type": "systemError"}}, {"id": "thread-1", "name": "coordinator#85"}},
		turns: []map[string]any{{"id": "turn-1", "status": "inProgress"}}}
	c := codexTool(t, d)
	if h, err := c.Start(context.Background(), codexSpec); err != nil || h["thread_id"] != "thread-1" {
		t.Fatalf("%v %v", h, err)
	}
	if got := strings.Join(d.calls, ","); got != "initialize,initialized,thread/list,thread/turns/list" || d.params["thread/turns/list"]["threadId"] != "thread-1" {
		t.Fatalf("calls %s", got)
	}
	d.turns, d.calls = nil, nil
	if _, err := c.Start(context.Background(), codexSpec); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.calls, ","); got != "initialize,initialized,thread/list,thread/turns/list,turn/start" {
		t.Fatalf("calls %s", got)
	}
}

// A start that fails after the thread exists archives the thread, and says so without the tokens.
func TestCodexStartFailureArchives(t *testing.T) {
	codexSpec := codexWorkerSpec(t)
	d := &daemon{params: map[string]map[string]any{}, failTurn: true}
	_, err := codexTool(t, d).Start(context.Background(), codexSpec)
	if err == nil || !strings.Contains(err.Error(), "model refused") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
	if d.calls[len(d.calls)-1] != "thread/archive" {
		t.Fatalf("calls %v", d.calls)
	}
	d = &daemon{params: map[string]map[string]any{}, failName: true}
	if _, err := codexTool(t, d).Start(context.Background(), codexSpec); err == nil || d.calls[len(d.calls)-1] != "thread/archive" {
		t.Fatalf("a failed name/set left the thread: %v %v", err, d.calls)
	}
	// A refused thread/start whose error quotes the request: the tokens are not in the error.
	d = &daemon{params: map[string]map[string]any{}, failNew: true}
	_, err = codexTool(t, d).Start(context.Background(), codexSpec)
	if err == nil || !strings.Contains(err.Error(), "invalid config") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
}

// Status by the thread's status; gone when archived (by the runner or in the app), failed, or
// no longer there. Stop interrupts the running turn and archives the thread; a thread archived
// already, or gone, is ended all the same.
func TestCodexStatusAndStop(t *testing.T) {
	codexSpec := codexWorkerSpec(t)
	d := &daemon{params: map[string]map[string]any{}, status: "active"}
	c := codexTool(t, d)
	h := Handle{"thread_id": "thread-1", "cwd": codexSpec.Worktree}
	for status, want := range map[string]State{
		"active":      {Alive: true, Activity: "busy"},
		"idle":        {Alive: true, Activity: "idle"},
		"notLoaded":   {Alive: true, Activity: "idle"},
		"systemError": {Alive: false, Reason: "the Codex thread failed (systemError)"},
	} {
		d.status = status
		if st, err := c.Status(context.Background(), "", h); err != nil || st != want {
			t.Errorf("%s: %+v %v", status, st, err)
		}
	}
	d.status, d.archived = "notLoaded", []map[string]any{{"id": "thread-1"}}
	if st, err := c.Status(context.Background(), "", h); err != nil || st.Alive || st.Reason != "archived in the Codex app" {
		t.Fatalf("archived by the owner: %+v %v", st, err)
	}
	d.archived = nil
	d.missing = true
	if st, err := c.Status(context.Background(), "", h); err != nil || st.Alive {
		t.Fatalf("missing: %+v %v", st, err)
	}
	d.missing = false
	d.turns = []map[string]any{{"id": "turn-2", "status": "inProgress"}, {"id": "turn-1", "status": "completed"}}
	d.calls = nil
	h2, err := c.Stop(context.Background(), "", h)
	if err != nil || h2["archived"] == "" {
		t.Fatalf("%v %v", h2, err)
	}
	if got := strings.Join(d.calls, ","); got != "initialize,initialized,thread/turns/list,turn/interrupt,thread/archive" ||
		d.params["turn/interrupt"]["turnId"] != "turn-2" || d.params["thread/turns/list"]["sortDirection"] != "desc" || d.params["thread/turns/list"]["itemsView"] != "notLoaded" {
		t.Fatalf("calls %s %v", got, d.params["turn/interrupt"])
	}
	if st, _ := c.Status(context.Background(), "", h2); st.Alive || st.Reason != "archived by the coordinator" {
		t.Fatalf("after stop: %+v", st)
	}
	d.noRoll, d.turns = true, nil
	if h3, err := c.Stop(context.Background(), "", h); err != nil || h3["archived"] == "" {
		t.Fatalf("a thread gone already: %v %v", h3, err)
	}
}

// The daemon down: status unknown this round (not reported as gone), stop fails (retried).
func TestCodexDaemonDown(t *testing.T) {
	c := &Codex{Socket: "/nonexistent/socket", MCPToken: func() (string, error) { return "", nil }, GitHubToken: func() (string, error) { return "", nil }}
	if _, err := c.Status(context.Background(), "", Handle{"thread_id": "x"}); err == nil {
		t.Fatal("a down daemon must not read as a gone thread")
	}
	if _, err := c.Stop(context.Background(), "", Handle{"thread_id": "x"}); err == nil {
		t.Fatal("a stop that reached nothing must fail")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A Codex thread in a public repository commits as the public identity.
func TestCodexStartInAPublicRepository(t *testing.T) {
	codexSpec := codexWorkerSpec(t)
	d := &daemon{params: map[string]map[string]any{}}
	spec := codexSpec
	spec.Payload.Public = &dispatch.Identity{Name: "acme", Email: "1+acme@users.noreply.github.com"}
	if _, err := codexTool(t, d).Start(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	cfg, _ := d.params["thread/start"]["config"].(map[string]any)
	env, _ := cfg["shell_environment_policy.set"].(map[string]any)
	if env["GIT_AUTHOR_NAME"] != "acme" || env["GIT_COMMITTER_EMAIL"] != "1+acme@users.noreply.github.com" || env["GH_TOKEN"] != "gh-secret" {
		t.Fatalf("env %v", env)
	}
}
