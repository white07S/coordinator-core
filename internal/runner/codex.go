package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Codex runs Codex workers as threads of the owner's app-server daemon, which owns them and puts
// them under remote control: JSON-RPC 2.0, one message per WebSocket text frame, over
// the daemon's Unix socket. A thread is started in the worktree on the chosen model, named for
// the issue (`<repo>#<n>`, which the owner sees in the app), and given the prompt as its first
// turn. Per thread, the configuration names the coordinator as its MCP server (as the worker
// agent) and sets the worker's GitHub environment for its commands; the tokens go over the
// socket, which only the owner can open, never on a command line.
//
// A thread lives in the daemon, not in a process: alive while the daemon can read it, busy while
// it is active, idle otherwise (also after a daemon restart: notLoaded). Ending it is the
// runner's own act: interrupt its running turn, then archive it. Gone: archived (by the runner,
// or by the owner in the app), failed (systemError, then archived), or no longer known to the
// daemon. A crash between thread/start and thread/name/set leaves an unnamed thread that a
// later start cannot adopt; it stays in the daemon, idle, for the owner to archive.
type Codex struct {
	Socket      string // the daemon's socket, ~/.codex/app-server-control/app-server-control.sock
	MCPURL      string
	MCPToken    func() (string, error)
	GitHubToken func() (string, error)
	Timeout     time.Duration // each call (default 30 s)
	// Servers names the owner's MCP servers (`codex mcp list --json`, names only): a reviewer's
	// thread turns every one off. nil: none to turn off. A failure refuses the start.
	Servers func(ctx context.Context) ([]string, error)
	// Dial opens the WebSocket (tests give a fake); nil dials Socket.
	Dial func(ctx context.Context) (*websocket.Conn, error)
}

// rpc is one connection to the daemon.
type rpc struct {
	conn *websocket.Conn
	next atomic.Int64
}

func (c *Codex) connect(ctx context.Context) (*rpc, error) {
	dial := c.Dial
	if dial == nil {
		dial = func(ctx context.Context) (*websocket.Conn, error) {
			client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", c.Socket)
			}}}
			conn, _, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: client})
			return conn, err
		}
	}
	conn, err := dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("codex daemon: %w", err)
	}
	conn.SetReadLimit(16 << 20)
	r := &rpc{conn: conn}
	if _, err := r.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "coordinator-runner", "version": "1"}}); err != nil {
		conn.Close(websocket.StatusInternalError, "")
		return nil, err
	}
	if err := r.notify(ctx, "initialized"); err != nil {
		conn.Close(websocket.StatusInternalError, "")
		return nil, err
	}
	return r, nil
}

func (r *rpc) close() { r.conn.Close(websocket.StatusNormalClosure, "") }

func (r *rpc) notify(ctx context.Context, method string) error {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	return r.conn.Write(ctx, websocket.MessageText, b)
}

// rpcError is the daemon's answer to a call that failed.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("codex daemon: error %d: %s", e.Code, e.Message)
}

// call sends a request and reads until its answer, skipping the notifications in between.
func (r *rpc) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := r.next.Add(1)
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := r.conn.Write(ctx, websocket.MessageText, b); err != nil {
		return nil, fmt.Errorf("codex daemon: %s: %w", method, err)
	}
	for {
		_, data, err := r.conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("codex daemon: %s: %w", method, err)
		}
		var msg struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if json.Unmarshal(data, &msg) != nil || msg.ID == nil || *msg.ID != id || msg.Method != "" {
			continue // a notification, a request of the daemon's own, or an answer to another call
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	}
}

// unknownThread says whether the daemon's error means it has no such thread (as against a
// failure to answer): "thread not loaded: <id>" from thread/read, "no rollout found for thread
// id …" from thread/archive (seen on daemon 0.172).
func unknownThread(err error) bool {
	var rerr *rpcError
	if !errors.As(err, &rerr) {
		return false
	}
	m := strings.ToLower(rerr.Message)
	return strings.Contains(m, "not loaded") || strings.Contains(m, "no rollout") || strings.Contains(m, "not found")
}

func (c *Codex) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	t := c.Timeout
	if t <= 0 {
		t = 30 * time.Second
	}
	return context.WithTimeout(ctx, t)
}

// Start starts the thread, names it and gives it its first turn. A thread already in the
// worktree under the issue's name (started before a crash, or before a lost report) is adopted,
// never started twice; one left without its first turn gets it.
func (c *Codex) Start(ctx context.Context, s Spec) (Handle, error) {
	if s.Payload.Review != nil {
		return c.startReview(ctx, s)
	}
	mcpToken, err := c.MCPToken()
	if err != nil {
		return nil, fmt.Errorf("the worker's MCP token: %w", err)
	}
	gh, err := c.GitHubToken()
	if err != nil {
		return nil, fmt.Errorf("the worker's GitHub token: %w", err)
	}
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	if id, turns, err := c.existing(ctx, r, s); err != nil {
		return nil, err
	} else if id != "" {
		if turns == 0 {
			if err := c.firstTurn(ctx, r, id, s); err != nil {
				return nil, err
			}
		}
		return Handle{"thread_id": id, "cwd": s.Worktree}, nil
	}
	params := map[string]any{
		"cwd": s.Worktree, "approvalPolicy": "never", "sandbox": "danger-full-access",
		"config": map[string]any{
			// The coordinator, as the worker agent, in place of the owner's own entry.
			"mcp_servers.coordinator": map[string]any{"url": c.MCPURL,
				"http_headers": map[string]string{"Authorization": "Bearer " + mcpToken}},
			// The worker's GitHub token and git over HTTPS, for the thread's commands.
			"shell_environment_policy.set": PublicEnv(WorkerEnv(gh), s.Payload.Public),
		},
	}
	if s.Payload.Model != "" {
		params["model"] = s.Payload.Model
	}
	res, err := r.call(ctx, "thread/start", params)
	if err != nil {
		return nil, redact(err, gh, mcpToken)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(res, &started); err != nil || started.Thread.ID == "" {
		return nil, fmt.Errorf("codex daemon: thread/start gave no thread id")
	}
	h := Handle{"thread_id": started.Thread.ID, "cwd": s.Worktree}
	if _, err := r.call(ctx, "thread/name/set", map[string]any{"threadId": started.Thread.ID, "name": s.Payload.Remote}); err != nil {
		return h, c.abandon(ctx, r, started.Thread.ID, err)
	}
	if err := c.firstTurn(ctx, r, started.Thread.ID, s); err != nil {
		return h, c.abandon(ctx, r, started.Thread.ID, err)
	}
	return h, nil
}

// startReview starts a reviewer's thread: its worktree the only writable place, a new thread (nothing of it is
// kept for later threads), no approvals to wait for, and the review endpoint with this review's
// token as its only MCP server: every server of the owner's configuration is turned off for it.
func (c *Codex) startReview(ctx context.Context, s Spec) (Handle, error) {
	rv := s.Payload.Review
	// Its one tool is approved ahead: in workspace-write with no approver, Codex refuses an MCP call
	// it would ask about ("requires approval, but approval policy is never":).
	config := map[string]any{"mcp_servers.review": map[string]any{"url": rv.URL,
		"http_headers": map[string]string{"Authorization": "Bearer " + rv.Token}, "default_tools_approval_mode": "approve"}}
	var names []string
	if c.Servers != nil {
		var err error
		if names, err = c.Servers(ctx); err != nil {
			return nil, fmt.Errorf("the owner's MCP servers, to turn off for a reviewer: %w", err)
		}
	}
	for _, n := range names {
		if n != "review" {
			config["mcp_servers."+n+".enabled"] = false
		}
	}
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer r.close()
	// Started before (a lost report, a crash before the runner saved it): adopted, not started
	// twice; its worktree is this review's alone, so the thread found there is this one.
	if id, turns, err := c.existing(ctx, r, s); err != nil {
		return nil, err
	} else if id != "" {
		if turns == 0 {
			if err := c.firstTurn(ctx, r, id, s); err != nil {
				return nil, err
			}
		}
		return Handle{"thread_id": id, "cwd": s.Worktree}, nil
	}
	// It runs like a worker: full access and no approvals, so its
	// tests and its one tool are never refused. Its temporary files and build cache are in a
	// folder of its own in the worktree (new, a name nobody chose), so no review reads another's.
	// The environment is the core one plus these, never the daemon's own (which may carry
	// secrets): no GitHub token.
	priv, err := os.MkdirTemp(s.Worktree, ".coordinator-review-")
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"tmp", "go-build"} {
		if err := os.Mkdir(filepath.Join(priv, d), 0o700); err != nil {
			return nil, err
		}
	}
	config["shell_environment_policy.inherit"] = "core"
	config["shell_environment_policy.set"] = reviewerShellEnv(priv)
	// A new stored thread, never resumed (an ephemeral one is dropped by the daemon once the runner
	// disconnects, before its turn ends: seen on 0.174). It reads and
	// writes no memories of other threads.
	config["features.memories"] = false
	config["memories.generate_memories"] = false // its transcript never feeds a later session's memories
	config["memories.use_memories"] = false
	params := map[string]any{"cwd": s.Worktree, "approvalPolicy": "never", "sandbox": "danger-full-access", "config": config}
	if s.Payload.Model != "" {
		params["model"] = s.Payload.Model
	}
	res, err := r.call(ctx, "thread/start", params)
	if err != nil {
		return nil, redact(err, rv.Token)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(res, &started); err != nil || started.Thread.ID == "" {
		return nil, fmt.Errorf("codex daemon: thread/start gave no thread id")
	}
	h := Handle{"thread_id": started.Thread.ID, "cwd": s.Worktree}
	if _, err := r.call(ctx, "thread/name/set", map[string]any{"threadId": started.Thread.ID, "name": s.Payload.Remote}); err != nil {
		return h, c.abandon(ctx, r, started.Thread.ID, err)
	}
	if err := c.firstTurn(ctx, r, started.Thread.ID, s); err != nil {
		return h, c.abandon(ctx, r, started.Thread.ID, err)
	}
	return h, nil
}

// readStatus is a thread's status ("active", "idle", ...), "" when the daemon no longer has it.
func readStatus(ctx context.Context, r *rpc, thread string) (string, error) {
	res, err := r.call(ctx, "thread/read", map[string]any{"threadId": thread, "includeTurns": false})
	if unknownThread(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var read struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	return read.Thread.Status.Type, json.Unmarshal(res, &read)
}

// reviewerShellEnv is a Codex reviewer's environment over the core one: ReviewEnv, and temporary
// files and the build cache in the review's own folder.
func reviewerShellEnv(priv string) map[string]string {
	env := ReviewEnv()
	if home, err := os.UserHomeDir(); err == nil {
		env["PATH"] = ToolPath(home)
	}
	env["TMPDIR"] = filepath.Join(priv, "tmp")
	env["GOCACHE"] = filepath.Join(priv, "go-build")
	env["GOFLAGS"], env["CARGO_NET_OFFLINE"] = "-mod=readonly", "true"
	return env
}

// stopEphemeral asks an ephemeral reviewer thread (started before reviewers had stored threads)
// to end: its turn is interrupted while it runs
// (a turn whose id was lost, in an adopted thread, is left to finish: its review's token is void
// by then). The thread, which the daemon cannot archive, stays idle in its memory; Status reports
// it gone once it is no longer active, so its place is held until it has truly stopped.
func (c *Codex) stopEphemeral(ctx context.Context, r *rpc, h Handle) (Handle, error) {
	st, err := readStatus(ctx, r, h["thread_id"])
	if err != nil {
		return h, err
	}
	if st == "active" && h["turn_id"] != "" {
		if _, err := r.call(ctx, "turn/interrupt", map[string]any{"threadId": h["thread_id"], "turnId": h["turn_id"]}); err != nil && !unknownThread(err) {
			return h, err
		}
	}
	out := Handle{}
	for k, v := range h {
		out[k] = v
	}
	if out["stop_requested"] == "" {
		out["stop_requested"] = time.Now().UTC().Format(time.RFC3339)
	}
	return out, nil
}

// CodexServers names the MCP servers Codex is configured with, from `codex mcp list --json`
// (which parses the configuration as Codex does, quoted table names and all). Only the names are
// kept: the listing shows tokens, so it is never logged or returned in an error.
func CodexServers(run Run, command string) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		out, err := run(ctx, nil, command, "mcp", "list", "--json")
		if err != nil {
			return nil, errors.New("codex mcp list --json failed")
		}
		var list []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(out, &list); err != nil {
			return nil, errors.New("codex mcp list --json: not a list")
		}
		names := make([]string, 0, len(list))
		for _, s := range list {
			names = append(names, s.Name)
		}
		return names, nil
	}
}

func (c *Codex) firstTurn(ctx context.Context, r *rpc, thread string, s Spec) error {
	_, err := c.startTurn(ctx, r, thread, s)
	return err
}

// startTurn gives the thread its prompt as a turn and returns the turn's id.
func (c *Codex) startTurn(ctx context.Context, r *rpc, thread string, s Spec) (string, error) {
	turn := map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": s.Payload.Prompt}}}
	if s.Payload.Effort != "" {
		turn["effort"] = s.Payload.Effort
	}
	res, err := r.call(ctx, "turn/start", turn)
	if err != nil {
		return "", err
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &started)
	return started.Turn.ID, nil
}

// existing finds the thread a start made before: not archived, in the worktree, under the
// issue's name; with its number of turns.
func (c *Codex) existing(ctx context.Context, r *rpc, s Spec) (string, int, error) {
	res, err := r.call(ctx, "thread/list", map[string]any{"cwd": s.Worktree, "archived": false, "limit": 100})
	if err != nil {
		return "", 0, err
	}
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res, &list); err != nil {
		return "", 0, err
	}
	for _, t := range list.Data {
		if t.Name != s.Payload.Remote || t.ID == "" || t.Status.Type == "systemError" {
			continue // another issue's, or a failed one (never adopted: it would end at once)
		}
		turns, err := c.turns(ctx, r, t.ID, 1)
		if err != nil {
			return "", 0, err
		}
		return t.ID, len(turns), nil
	}
	return "", 0, nil
}

type turn struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// turns lists a thread's latest turns, newest first, without their items (a long worker's
// whole thread would not fit in one message).
func (c *Codex) turns(ctx context.Context, r *rpc, thread string, limit int) ([]turn, error) {
	res, err := r.call(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": limit,
		"sortDirection": "desc", "itemsView": "notLoaded"})
	if err != nil {
		return nil, err
	}
	var page struct {
		Data []turn `json:"data"`
	}
	return page.Data, json.Unmarshal(res, &page)
}

// archived says whether the thread is among the archived threads of its folder.
func (c *Codex) archived(ctx context.Context, r *rpc, h Handle) (bool, error) {
	if h["cwd"] == "" {
		return false, nil
	}
	res, err := r.call(ctx, "thread/list", map[string]any{"cwd": h["cwd"], "archived": true, "limit": 100})
	if err != nil {
		return false, err
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res, &list); err != nil {
		return false, err
	}
	for _, t := range list.Data {
		if t.ID == h["thread_id"] {
			return true, nil
		}
	}
	return false, nil
}

// abandon archives a thread whose start did not complete, so that no half-started worker is
// left; on a fresh connection and deadline, since the start's may be what ran out.
func (c *Codex) abandon(_ context.Context, _ *rpc, thread string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := c.connect(ctx)
	if err == nil {
		defer r.close()
		_, err = r.call(ctx, "thread/archive", map[string]any{"threadId": thread})
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("and the thread %s could not be archived: %w", thread, err))
	}
	return cause
}

// Status reads the thread.
func (c *Codex) Status(ctx context.Context, _ string, h Handle) (State, error) {
	if h["archived"] != "" {
		return State{Alive: false, Reason: "archived by the coordinator"}, nil
	}
	if h["ephemeral"] != "" && h["stop_requested"] != "" {
		ctx, cancel := c.ctx(ctx)
		defer cancel()
		r, err := c.connect(ctx)
		if err != nil {
			return State{}, err
		}
		defer r.close()
		st, err := readStatus(ctx, r, h["thread_id"])
		if err != nil {
			return State{}, err
		}
		if st == "active" {
			return State{Alive: true, Activity: "busy"}, nil // asked to end, still finishing its turn
		}
		return State{Alive: false, Reason: "ended by the coordinator"}, nil
	}
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.connect(ctx)
	if err != nil {
		return State{}, err // the daemon is down or changed: not reported this round
	}
	defer r.close()
	res, err := r.call(ctx, "thread/read", map[string]any{"threadId": h["thread_id"], "includeTurns": false})
	if unknownThread(err) {
		return State{Alive: false, Reason: "the Codex daemon no longer has the thread"}, nil
	}
	if err != nil {
		return State{}, err
	}
	var read struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(res, &read); err != nil {
		return State{}, err
	}
	switch read.Thread.Status.Type {
	case "active":
		return State{Alive: true, Activity: "busy"}, nil
	case "idle":
		return State{Alive: true, Activity: "idle"}, nil
	case "notLoaded": // after a daemon restart; or archived, by the owner in the app
		archived, err := c.archived(ctx, r, h)
		if err != nil {
			return State{}, err
		}
		if archived {
			return State{Alive: false, Reason: "archived in the Codex app"}, nil
		}
		return State{Alive: true, Activity: "idle"}, nil
	case "systemError":
		// Archived, so that a later claim of the issue does not find it (best effort: it is gone either way).
		_, _ = r.call(ctx, "thread/archive", map[string]any{"threadId": h["thread_id"]})
		return State{Alive: false, Reason: "the Codex thread failed (systemError)"}, nil
	}
	return State{Alive: true}, nil // a status this runner does not know: alive, activity unknown
}

// Stop interrupts the running turn, if any, and archives the thread.
func (c *Codex) Stop(ctx context.Context, _ string, h Handle) (Handle, error) {
	if h["archived"] != "" {
		return h, nil
	}
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.connect(ctx)
	if err != nil {
		return h, err
	}
	defer r.close()
	if h["ephemeral"] != "" {
		return c.stopEphemeral(ctx, r, h)
	}
	turns, err := c.turns(ctx, r, h["thread_id"], 5)
	if err != nil && !unknownThread(err) {
		return h, err
	}
	for _, t := range turns {
		if t.Status == "inProgress" {
			if _, err := r.call(ctx, "turn/interrupt", map[string]any{"threadId": h["thread_id"], "turnId": t.ID}); err != nil {
				return h, err
			}
		}
	}
	if _, err := r.call(ctx, "thread/archive", map[string]any{"threadId": h["thread_id"]}); err != nil {
		// Archived already (by the owner) or no longer there: ended all the same.
		gone := unknownThread(err)
		if !gone {
			if a, aerr := c.archived(ctx, r, h); aerr == nil && a {
				gone = true
			}
		}
		if !gone {
			return h, err
		}
	}
	out := Handle{}
	for k, v := range h {
		out[k] = v
	}
	out["archived"] = time.Now().UTC().Format(time.RFC3339)
	return out, nil
}
