package main

import (
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/mcpserver"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/status"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/web"
)

// statusServer is the status page's own listener, nil when server.status_listen is off. It
// is a server of its own, so that what it serves can never include /mcp or the runner's API, and
// it answers in every instance: the snapshot is read from the store, not from the leader.
// The page is the one built into the program, or the folder webDir names (WEB_DIR) instead; a
// theme (server.status_theme) is read once, here, and a theme that cannot be read is an error.
func statusServer(cfg config.Config, s *store.Store, webDir string, log *slog.Logger) (*http.Server, error) {
	if cfg.Server.StatusListen == "" {
		return nil, nil
	}
	page := web.Dist()
	if webDir != "" {
		page = os.DirFS(webDir)
	}
	var theme *status.Theme
	if t := cfg.Server.StatusTheme; t != nil {
		css, err := os.ReadFile(t.CSS)
		if err != nil {
			return nil, fmt.Errorf("server.status_theme: %w", err)
		}
		theme = &status.Theme{CSS: css, Attributes: t.Attributes}
		if err := status.CheckTheme(page, theme); err != nil {
			return nil, fmt.Errorf("server.status_theme: the page cannot take it: %w", err)
		}
	}
	_, port, _ := net.SplitHostPort(cfg.Server.StatusListen)
	return &http.Server{Addr: cfg.Server.StatusListen, ReadHeaderTimeout: 10 * time.Second,
		Handler: mcpserver.HostsOnly(port, cfg.Server.StatusHosts, statusHandler(cfg, s, page, theme, log))}, nil
}

// statusHandler is what the status listener serves, before the Host check.
func statusHandler(cfg config.Config, s *store.Store, page fs.FS, theme *status.Theme, log *slog.Logger) http.Handler {
	co := cfg.Coordinator
	in := status.Inputs{Deployment: co.Deployment, LeaderName: co.Leader.Name, Logins: cfg.AuthPolicy(),
		DispatcherEnabled: co.Dispatcher.Enabled, PollInterval: or(cfg.Tracker.GitHub.PollInterval.Duration, poller.DefaultInterval)}
	claimSvc := newClaims(cfg, s)
	in.Budget = claimSvc.Budget
	// Only what the dispatcher's answers need: it runs nothing here.
	in.Dispatch = &dispatch.Dispatcher{Claims: claimSvc, Workers: dispatchWorkers(cfg), Places: dispatchPlaces(cfg),
		EndAfter: co.Dispatcher.EndAfter.Duration}
	return status.Handler(func(r *http.Request) (status.Snapshot, error) {
		return status.Read(r.Context(), s, in)
	}, page, theme, log)
}
