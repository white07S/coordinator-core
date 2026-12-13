package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/status"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// The status listener answers loopback on its own port and its front-door names, serves the
// page, and never the MCP endpoint, the runner's API or /healthz of the main listener.
func TestStatusListener(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("page"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	cfg.Server.Listen, cfg.Server.StatusListen = "127.0.0.1:8536", "127.0.0.1:8538"
	cfg.Server.StatusHosts = []string{"status.example.com"}
	if srv, err := statusServer(config.Config{}, nil, dir, nil); srv != nil || err != nil {
		t.Fatal("status_listen empty: no listener")
	}
	srv, err := statusServer(cfg, nil, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if srv.Addr != "127.0.0.1:8538" {
		t.Fatalf("addr %s", srv.Addr)
	}
	for _, c := range []struct {
		host, origin, path string
		want               int
	}{
		{"127.0.0.1:8538", "", "/", http.StatusOK},
		{"localhost:8538", "", "/", http.StatusOK},
		{"status.example.com", "", "/", http.StatusOK},
		{"Status.Example.com:443", "", "/", http.StatusOK},
		{"status.example.com", "https://status.example.com", "/", http.StatusOK},
		{"status.example.com", "https://evil.example", "/", http.StatusForbidden},
		{"127.0.0.1:8538", "https://127.0.0.1:8538", "/", http.StatusForbidden}, // https only for a named host
		{"127.0.0.1:8536", "", "/", http.StatusForbidden},                       // the MCP port's name
		{"evil.example", "", "/", http.StatusForbidden},
		{"example.com", "", "/", http.StatusForbidden},
		{"127.0.0.1:8538", "", "/mcp", http.StatusNotFound},
		{"127.0.0.1:8538", "", "/runner/v1/sync", http.StatusNotFound},
		{"127.0.0.1:8538", "", "/healthz", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		req.Host = c.host
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s (origin %q): %d, want %d", c.host, c.path, c.origin, rec.Code, c.want)
		}
	}
}

// A browser's cross-site request is refused on the status listener too (the MCP listener's rule).
func TestStatusListenerCrossSite(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("page"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	cfg.Server.Listen, cfg.Server.StatusListen = "127.0.0.1:8536", "127.0.0.1:8538"
	cfg.Server.StatusHosts = []string{"status.example.com"}
	srv, err := statusServer(cfg, nil, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for site, want := range map[string]int{"cross-site": http.StatusForbidden, "same-origin": http.StatusOK, "none": http.StatusOK} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "status.example.com"
		req.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Sec-Fetch-Site %s: %d, want %d", site, rec.Code, want)
		}
	}
}

func TestStatusConfig(t *testing.T) {
	cfg, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.StatusListen != "127.0.0.1:8538" {
		t.Errorf("the example file turns the page on at 8538: %q", cfg.Server.StatusListen)
	}
}

// Without WEB_DIR the page built into the program is served; a theme that cannot be read stops
// the start.
func TestStatusEmbeddedPageAndTheme(t *testing.T) {
	var cfg config.Config
	cfg.Server.Listen, cfg.Server.StatusListen = "127.0.0.1:8536", "127.0.0.1:8538"
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := statusServer(cfg, nil, "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "127.0.0.1:8538"
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		return rec
	}
	rec := get()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<div id="root">`) {
		t.Fatalf("embedded page: %d %.200s", rec.Code, rec.Body)
	}
	cfg.Server.StatusTheme = &config.StatusTheme{CSS: filepath.Join(t.TempDir(), "missing.css")}
	if _, err := statusServer(cfg, nil, "", quiet); err == nil {
		t.Fatal("a theme that cannot be read was accepted")
	}
	css := filepath.Join(t.TempDir(), "theme.css")
	if err := os.WriteFile(css, []byte(":root{--bg:#123456}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Server.StatusTheme = &config.StatusTheme{CSS: css, Attributes: map[string]string{"data-theme": "midnight"}}
	srv, err = statusServer(cfg, nil, "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	rec = get()
	if !strings.Contains(rec.Body.String(), `data-theme="midnight"`) || !strings.Contains(rec.Body.String(), `href="/theme.css"`) {
		t.Fatalf("themed page: %.300s", rec.Body)
	}
}

// The production wiring: /api/status as the listener serves it has a lane per written repository,
// with its places, and the machine's cap, from the configuration.
func TestStatusLanesFromConfig(t *testing.T) {
	cfg, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tracker.GitHub.WriteScope = &[]config.ScopeRule{{Repository: "acme/api"}, {Repository: "acme/web"}}
	s := storetest.OpenSchema(t, "test_status_wiring") // no agent registered in it
	rec := httptest.NewRecorder()
	statusHandler(cfg, s, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var got status.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
	}
	if len(got.Lanes) != 2 || got.Lanes[0].Repo != "acme/api" || got.Lanes[1].Repo != "acme/web" ||
		len(got.Lanes[0].Places) != 2 || got.Lanes[0].Places[0].WorkersMax == 0 || got.Machine.Max != 4 {
		t.Errorf("lanes %+v, machine %+v", got.Lanes, got.Machine)
	}
}

// /api/status says a fix round is held once its session's turn has been over for the configured
// end_after, as the dispatcher counts it, not for the default.
func TestStatusHeldFixFollowsEndAfter(t *testing.T) {
	cfg, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	s := storetest.OpenSchema(t, "test_status_held")
	if err := s.InTx(t.Context(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `insert into agents (name, provider, token_hash) values ('worker', 'claude', 'x')`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `with s as (
				insert into sessions (agent, provider, started_by, state, activity, activity_at)
				values ('worker', 'claude', 'dispatcher', 'running', 'waiting', now() - interval '2 minutes') returning id)
			insert into claims (repo, issue, agent, session_id, fence, state, pull_number, changes_requested, fix_base_sha)
			select 'acme/api', 1, 'worker', id, 1, 'review', 2, true, 'base' from s`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for endAfter, want := range map[time.Duration]bool{time.Minute: true, 15 * time.Minute: false} {
		cfg.Coordinator.Dispatcher.EndAfter.Duration = endAfter
		rec := httptest.NewRecorder()
		statusHandler(cfg, s, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var got status.Snapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Claims) != 1 {
			t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
		}
		if held := got.Claims[0].Held != nil; held != want {
			t.Errorf("end_after %s: held %v, want %v", endAfter, held, want)
		}
	}
}
