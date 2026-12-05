package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/white07S/coordinator-core/internal/intake"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// logSink collects the server's JSON log records.
type logSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }

func (s *logSink) raw() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// records returns every log record as a map.
func (s *logSink) records(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(s.raw()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		out = append(out, m)
	}
	return out
}

// toolCalls returns the logged tools/call records as "agent tool" strings.
func (s *logSink) toolCalls(t *testing.T) []string {
	var out []string
	for _, r := range s.records(t) {
		if r["msg"] == "mcp call" && r["method"] == "tools/call" {
			out = append(out, fmt.Sprintf("%v %v", r["agent"], r["tool"]))
		}
	}
	return out
}

// testServer serves the MCP handler at /mcp. Its handler can be replaced by a new instance, as a
// restart of the coordinator would.
type testServer struct {
	*httptest.Server
	s     *store.Store
	logs  *logSink
	tools []func(*mcp.Server)
	h     atomic.Pointer[http.Handler]
	// listen is the server's real address: the handler checks Host and Origin against its port,
	// as in production.
	listen string
}

func serve(t *testing.T, s *store.Store) *testServer {
	t.Helper()
	ts := &testServer{s: s, logs: &logSink{}}
	ts.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		(*ts.h.Load()).ServeHTTP(w, r)
	}))
	ts.listen = ts.Listener.Addr().String()
	ts.restart()
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// restart swaps in a new handler, with nothing carried over from the old one.
func (ts *testServer) restart() {
	h := Handler(ts.s, slog.New(slog.NewJSONHandler(ts.logs, nil)), "test", ts.listen, ts.tools...)
	ts.h.Store(&h)
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}, MaxRetries: -1,
	}, nil)
	if err == nil {
		t.Cleanup(func() { cs.Close() })
	}
	return cs, err
}

func listSessionsCall(cs *mcp.ClientSession) error {
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_sessions"})
	if err == nil && res.IsError {
		err = fmt.Errorf("tool error: %+v", res.Content)
	}
	return err
}

// post sends one raw JSON-RPC request, as a client that skipped initialization would.
func post(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const callListSessions = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_sessions","arguments":{}}}`

func TestRefusedRequestsReachNoTool(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	agent := shortName()
	token, err := IssueToken(context.Background(), s, agent, "other", false)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"no token": "", "wrong token": "not-a-token", "one character more": token + "x"} {
		for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, callListSessions} {
			if status, _ := post(t, ts.URL, tok, body); status != http.StatusUnauthorized {
				t.Errorf("%s: status %d, want 401", name, status)
			}
		}
	}
	if calls := ts.logs.toolCalls(t); len(calls) != 0 {
		t.Fatalf("a refused request reached a tool: %v", calls)
	}
	refusals := 0
	for _, r := range ts.logs.records(t) {
		if r["msg"] == "mcp: request refused" && r["status"] == float64(401) {
			refusals++
		}
	}
	if refusals != 6 {
		t.Fatalf("%d refusals logged, want 6", refusals)
	}
}

// Every request is checked: a client already connected loses access the moment its agent is
// disabled or its token replaced.
func TestEveryCallIsCheckedAgain(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	agent := shortName()
	token, _ := IssueToken(context.Background(), s, agent, "other", false)
	cs, err := connect(t, ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := listSessionsCall(cs); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `update agents set disabled_at = now() where name = $1`, agent)
	if err := listSessionsCall(cs); err == nil || !strings.Contains(err.Error(), "401") && !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("a disabled agent's open client: want a 401, got %v", err)
	}
	if status, _ := post(t, ts.URL, token, callListSessions); status != http.StatusUnauthorized {
		t.Fatalf("a disabled agent's token: status %d, want 401", status)
	}
	if _, err := IssueToken(context.Background(), s, agent, "other", false); !errors.Is(err, ErrAgentDisabled) {
		t.Fatalf("a disabled agent got a token without enable: %v", err)
	}
	if _, err := IssueToken(context.Background(), s, agent, "claude", true); !errors.Is(err, ErrOtherProvider) {
		t.Fatalf("an agent's provider changed silently: %v", err)
	}
	if _, err := IssueToken(context.Background(), s, agent, "other", true); err != nil { // re-enabled, new token
		t.Fatal(err)
	}
	if err := listSessionsCall(cs); err == nil || !strings.Contains(err.Error(), "401") && !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("a replaced token's open client: want a 401, got %v", err)
	}
	if n := len(ts.logs.toolCalls(t)); n != 1 {
		t.Fatalf("%d tool calls ran, want only the first", n)
	}
}

// A restart of the coordinator (a new handler, nothing carried over) does not break a connected
// client: the server keeps no MCP session.
func TestClientSurvivesARestart(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	token, _ := IssueToken(context.Background(), s, shortName(), "other", false)
	cs, err := connect(t, ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	ts.restart()
	if err := listSessionsCall(cs); err != nil {
		t.Fatalf("a call after a restart failed: %v", err)
	}
}

// A database failure while checking a token is a 500, logged with its cause, never with the token.
func TestTokenCheckFailureIsLogged(t *testing.T) {
	broken, err := store.Open(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Skip(err)
	}
	storetest.Open(t) // skips without a database
	broken.Close()    // every query now fails
	ts := serve(t, broken)
	status, body := post(t, ts.URL, "some-token", callListSessions)
	if status != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", status)
	}
	if strings.Contains(body, "some-token") || strings.Contains(ts.logs.raw(), "some-token") {
		t.Fatal("the token appears in the response or the log")
	}
	if strings.Contains(body, "closed pool") || strings.Contains(body, "pgx") || strings.Contains(body, "127.0.0.1") {
		t.Fatalf("the response leaks the database error: %q", body)
	}
	var cause, refusal bool
	for _, r := range ts.logs.records(t) {
		cause = cause || (r["msg"] == "mcp: could not check a token" && r["err"] != nil)
		refusal = refusal || (r["msg"] == "mcp: request refused" && r["status"] == float64(500))
	}
	if !cause || !refusal {
		t.Fatalf("cause logged %v, refusal logged %v:\n%s", cause, refusal, ts.logs.raw())
	}
}

func TestOnlyTheHashIsStored(t *testing.T) {
	s := storetest.Open(t)
	agent := shortName()
	token, err := IssueToken(context.Background(), s, agent, "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	err = s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select token_hash from agents where name = $1`, agent).Scan(&stored)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Report only properties, never the stored bytes: if storage regressed, they would be the token.
	if !bytes.Equal(stored, hashToken(token)) {
		t.Fatalf("the stored value (%d bytes) is not the token's SHA-256", len(stored))
	}
	if _, err := IssueToken(context.Background(), s, "Bad Name", "claude", false); err == nil {
		t.Error("a bad agent name was accepted")
	}
}

// Two agents calling at once: each call is logged with its own agent, on the same record as the
// tool; neither token nor hash appears in the log.
func TestEachCallIsLoggedWithItsAgent(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	a, b := shortName(), shortName()
	tokA, _ := IssueToken(context.Background(), s, a, "claude", false)
	tokB, _ := IssueToken(context.Background(), s, b, "codex", false)
	exec(t, s, `insert into sessions (agent, provider, model, repo, issue, started_by, state, remote_name)
		values ($1, 'codex', 'gpt-test', 'o/r', 7, 'dispatcher', 'running', 'o/r#7')`, b)
	csA, err := connect(t, ts.URL, tokA)
	if err != nil {
		t.Fatal(err)
	}
	csB, err := connect(t, ts.URL, tokB)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(2)
		go func() { defer wg.Done(); _ = listSessionsCall(csA) }()
		go func() { defer wg.Done(); _ = listSessionsCall(csB) }()
	}
	wg.Wait()
	count := map[string]int{}
	for _, c := range ts.logs.toolCalls(t) {
		count[c]++
	}
	if count[a+" list_sessions"] != 5 || count[b+" list_sessions"] != 5 || len(count) != 2 {
		t.Fatalf("logged calls: %v", count)
	}
	raw := ts.logs.raw()
	for _, secret := range []string{tokA, tokB, hex.EncodeToString(hashToken(tokA)),
		base64.StdEncoding.EncodeToString(hashToken(tokB))} {
		if strings.Contains(raw, secret) {
			t.Fatal("a token or its hash is in the log")
		}
	}

	// And the tool's answer: b's session, with its fields.
	res, err := csB.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_sessions"})
	if err != nil {
		t.Fatal(err)
	}
	var out listSessionsOut
	raw2, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(raw2, &out)
	found := false
	for _, x := range out.Sessions {
		if x.Agent == b {
			found = x.Issue == "o/r#7" && x.Model == "gpt-test" && x.RemoteName == "o/r#7" && x.AgeSeconds >= 0
		}
	}
	if !found {
		t.Fatalf("b's session is not listed right: %+v", out.Sessions)
	}
}

// A request with a Host other than loopback (DNS rebinding) is refused before any token is looked
// up, and logged.
func TestForeignHostRefusedBeforeTheToken(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(callListSessions))
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer junk")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", resp.StatusCode)
	}
	if strings.Contains(ts.logs.raw(), "could not check a token") {
		t.Fatal("the token was looked up for a foreign Host")
	}
}

// shortName is a unique agent name within the 41-character limit.
func shortName() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("t-%x", b)
}

func exec(t *testing.T, s *store.Store, sql string, args ...any) {
	t.Helper()
	err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Host and Origin: a foreign Host is refused; so is a foreign Origin, on any method; a
// request without an Origin (a command-line client) passes to the token check; with a listen port
// configured, another port is foreign too.
func TestLocalOnly(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	for _, c := range []struct {
		name, method, host, origin, port string
		want                             int
	}{
		{"cli, no origin", http.MethodPost, "127.0.0.1:8536", "", "8536", http.StatusTeapot},
		{"localhost name", http.MethodPost, "localhost:8536", "", "8536", http.StatusTeapot},
		{"ipv6 loopback", http.MethodPost, "[::1]:8536", "", "8536", http.StatusTeapot},
		{"foreign host", http.MethodPost, "evil.example:8536", "", "8536", http.StatusForbidden},
		{"loopback, other port", http.MethodPost, "127.0.0.1:9999", "", "8536", http.StatusForbidden},
		{"no port, default", http.MethodPost, "127.0.0.1", "", "8536", http.StatusForbidden},
		{"foreign origin, POST", http.MethodPost, "127.0.0.1:8536", "https://evil.example", "8536", http.StatusForbidden},
		{"foreign origin, GET", http.MethodGet, "127.0.0.1:8536", "https://evil.example", "8536", http.StatusForbidden},
		{"local page, other port", http.MethodGet, "127.0.0.1:8536", "http://localhost:3000", "8536", http.StatusForbidden},
		{"other loopback name", http.MethodGet, "127.0.0.1:8536", "http://localhost:8536", "8536", http.StatusForbidden},
		{"null origin", http.MethodGet, "127.0.0.1:8536", "null", "8536", http.StatusForbidden},
		{"own origin", http.MethodGet, "127.0.0.1:8536", "http://127.0.0.1:8536", "8536", http.StatusTeapot},
		{"tests: any port", http.MethodPost, "127.0.0.1:41234", "", "", http.StatusTeapot},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, "http://"+c.host+"/mcp", nil)
			req.Host = c.host
			if c.origin != "" {
				req.Header.Set("Origin", c.origin)
			}
			rec := httptest.NewRecorder()
			localOnly(c.port, ok).ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status %d, want %d", rec.Code, c.want)
			}
		})
	}
}

// Through the whole handler: a foreign Origin is refused before the token is looked up.
func TestForeignOriginRefusedBeforeTheToken(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/mcp", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Authorization", "Bearer junk")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// 403, not 401: refused before the (junk) token is looked at.
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", resp.StatusCode)
	}
}

// A browser marks a cross-site request with Sec-Fetch-Site even when it sends no Origin (an
// image, a no-cors GET): refused; a CLI sends none; same-origin and none (typed by hand) pass.
func TestCrossSiteFetchRefused(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	for site, want := range map[string]int{"": http.StatusTeapot, "same-origin": http.StatusTeapot, "none": http.StatusTeapot,
		"cross-site": http.StatusForbidden, "same-site": http.StatusForbidden} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8536/mcp", nil)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		localOnly("8536", ok).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Sec-Fetch-Site %q: %d, want %d", site, rec.Code, want)
		}
	}
}

// Through the whole handler, on its real port: the same loopback name on another port is
// refused; the right one reaches the token check (401 for a junk token, not 403).
func TestPortIsEnforcedEndToEnd(t *testing.T) {
	s := storetest.Open(t)
	ts := serve(t, s)
	_, port, _ := net.SplitHostPort(ts.listen)
	other := "1"
	if port == "1" {
		other = "2"
	}
	for host, want := range map[string]int{"127.0.0.1:" + port: http.StatusUnauthorized, "127.0.0.1:" + other: http.StatusForbidden} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(callListSessions))
		req.Host = host
		req.Header.Set("Authorization", "Bearer junk")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %s: %d, want %d", host, resp.StatusCode, want)
		}
	}
}

// The coordinator's own name is never an MCP agent's (its split parts skip the duplicate
// check against their parent).
func TestNoTokenForTheCoordinatorsName(t *testing.T) {
	if _, err := IssueToken(context.Background(), nil, intake.SplitAgent, "claude", false); err == nil ||
		!strings.Contains(err.Error(), "the coordinator's own") {
		t.Fatalf("%v", err)
	}
}
