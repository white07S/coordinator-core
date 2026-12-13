// The coordinator: /healthz, the MCP endpoint /mcp for agents, and, in the instance holding the
// leader lease, the outbox, the poller, reconcile and the sweeps (DESIGN §6). It reads one
// configuration file (internal/config): -config, else CONFIG_FILE, else config/coordinator.json.
//
// `coordinator build-agent` runs one build job on a build host (DESIGN, "Build host").
//
// `coordinator migrate` brings the database to this build's schema as its owner, from
// DATABASE_OWNER_URL (a deploy runs it once before the new program starts): into the schema of
// the configuration file when one is given (-config or CONFIG_FILE), else public.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/runner"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/mcpserver"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/scope"
	"github.com/white07S/coordinator-core/internal/store"
)

// version is set at build time (-ldflags "-X main.version=…"); "dev" otherwise. init replaces
// "dev" with the main module's version when the build information has one.
var version = "dev"

func init() { version = resolveVersion(version, debug.ReadBuildInfo) }

// shutdownDeadline bounds a graceful stop (DESIGN §6).
const shutdownDeadline = 30 * time.Second

// rootHandler is what the server serves: every path, not only /mcp, answers only this machine's
// own clients.
func rootHandler(listen string, mcp, review, runnerAPI http.Handler) http.Handler {
	_, port, _ := net.SplitHostPort(listen)
	return mcpserver.LocalOnly(port, handler(mcp, review, runnerAPI))
}

// handler is everything the server answers.
func handler(mcp, review, runnerAPI http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	if mcp != nil {
		mux.Handle("/mcp", mcp)
	}
	if review != nil { // reviewer sessions' one tool
		mux.Handle("/review", review)
	}
	if runnerAPI != nil {
		mux.Handle("/runner/v1/sync", runnerAPI)
	}
	return mux
}

func main() {
	if len(os.Args) > 1 && kitCommands[os.Args[1]] {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := kitMain(ctx, os.Args[1], os.Args[2:], os.Stdout)
		stop()
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "build" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		code, err := buildCommand(ctx, os.Args[2:], os.Stdout, os.Stderr)
		stop()
		if err != nil {
			log.Fatal(err)
		}
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == "build-agent" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		err := buildAgent(ctx, os.Args[2:], os.Stdin, os.Stdout)
		stop()
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	a, err := parseArgs(os.Args[1:], os.LookupEnv)
	if err == nil {
		switch a.command {
		case "":
			err = serve(a.config)
		case "migrate":
			err = migrate(context.Background(), os.Getenv("DATABASE_OWNER_URL"), a.explicitConfig())
		case "would-write":
			err = wouldWrite(context.Background(), a.config, a.arg1)
		case "runner":
			err = runRunner(a.runnerConfig())
		case "runner-hook":
			err = runnerHook(a.arg1, a.arg2)
		case "review-gate":
			err = reviewGate(context.Background(), a.config, a.arg1, a.arg2)
		case "review-again":
			err = reviewAgain(context.Background(), a.config, a.arg1, a.arg2, a.arg3)
		case "handoff-push":
			err = handoffPush(context.Background(), a.config, "config/runner.json", a.arg1, a.arg2)
		case "refactor-sweep":
			err = refactorSweep(context.Background(), a.config, "config/runner.json", a.arg1)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
}

// args is the command line: a command ("" serves), its operands, and the configuration file.
type args struct {
	command          string
	arg1, arg2, arg3 string // operands: would-write [repo]; runner-hook session-end <state dir>; review-again <repo> <pull> [all]; handoff-push <repo> <issue>
	config           string
	explicit         bool // given by -config or CONFIG_FILE, not the default
	flagConfig       bool // given by -config
}

// runnerConfig is the runner's file: the one given, else config/runner.json (the runner does
// not read the service's CONFIG_FILE).
func (a args) runnerConfig() string {
	if a.flagConfig {
		return a.config
	}
	return "config/runner.json"
}

// explicitConfig is the configuration file if one was given, else "".
func (a args) explicitConfig() string {
	if a.explicit {
		return a.config
	}
	return ""
}

// commands: the operands each takes, at least and at most.
var commands = map[string][2]int{"": {0, 0}, "migrate": {0, 0}, "would-write": {0, 1},
	"runner": {0, 0}, "runner-hook": {2, 2}, "review-gate": {2, 2}, "review-again": {2, 3},
	"handoff-push": {2, 2}, "refactor-sweep": {0, 1}}

const usageText = "usage: coordinator [-config file] [migrate | would-write [repo] | runner | runner-hook session-end <state dir> | review-gate <repo> <pull> | review-again <repo> <pull> [all] | handoff-push <repo> <issue> | refactor-sweep [dry-run] | build [flags] -- command [args...] | build-agent [flags]]"

func parseArgs(argv []string, env func(string) (string, bool)) (args, error) {
	fs := flag.NewFlagSet("coordinator", flag.ContinueOnError)
	def, given := env("CONFIG_FILE")
	if given && def == "" {
		// Chosen but empty: never fall back to a default (migrate would then use public).
		return args{}, errors.New("CONFIG_FILE is set but empty")
	}
	if !given {
		def = "config/coordinator.json"
	}
	path := fs.String("config", def, "the configuration file (default: CONFIG_FILE, else config/coordinator.json)")
	if err := fs.Parse(argv); err != nil {
		return args{}, err
	}
	a := args{command: fs.Arg(0)}
	n, ok := commands[a.command]
	if !ok {
		return args{}, fmt.Errorf("%s; got %q", usageText, fs.Args())
	}
	operands := fs.Args()
	if a.command != "" { // flags may follow the command too: `coordinator migrate -config x`
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return args{}, err
		}
		operands = fs.Args()
	}
	if len(operands) < n[0] || len(operands) > n[1] {
		return args{}, fmt.Errorf("%s; got %q", usageText, operands)
	}
	if len(operands) > 0 {
		a.arg1 = operands[0]
	}
	if len(operands) > 1 {
		a.arg2 = operands[1]
	}
	if len(operands) > 2 {
		a.arg3 = operands[2]
	}
	a.config, a.explicit = *path, given
	fs.Visit(func(f *flag.Flag) {
		a.explicit = a.explicit || f.Name == "config"
		a.flagConfig = a.flagConfig || f.Name == "config"
	})
	if a.config == "" {
		return args{}, errors.New("-config is empty")
	}
	return a, nil
}

// deploymentStore opens the database of the configuration at path, as its deployment.
func deploymentStore(ctx context.Context, path string) (*store.Store, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	return deploymentStoreOf(ctx, cfg)
}

// deploymentStoreOf opens the configuration's database, as its deployment.
func deploymentStoreOf(ctx context.Context, cfg config.Config) (*store.Store, error) {
	url, err := cfg.DatabaseURL()
	if err != nil {
		return nil, err
	}
	s, err := store.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	return s.WithSession(cfg.Session()), nil
}

// reviewGate prints the merge gate's checks for a worker's pull request and fails unless
// all hold. Read-only.
func reviewGate(ctx context.Context, path, repo, pull string) error {
	n, err := strconv.Atoi(strings.TrimPrefix(pull, "#"))
	if err != nil || n <= 0 {
		return fmt.Errorf("review-gate: %q is not a pull request number", pull)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	token, err := cfg.GitHubToken()
	if err != nil {
		return err
	}
	s, err := deploymentStoreOf(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	checks, err := reviews.Gate(ctx, s, github.New(token, github.Options{BaseURL: cfg.Tracker.GitHub.APIURL}), repo, n)
	if err != nil {
		return err
	}
	for _, c := range checks {
		mark := "FAIL"
		if c.OK {
			mark = "ok  "
		}
		fmt.Printf("%s %-20s %s\n", mark, c.Name, c.Detail)
	}
	if !reviews.Passed(checks) {
		return fmt.Errorf("review-gate: %s#%d may not be merged yet", repo, n)
	}
	fmt.Printf("%s#%d passes the gate: CI green, a clean cross-model review of its head, nothing still requested, no CI files.\n", repo, n)
	return nil
}

// reviewAgain sets a pull request's last independent review aside, so its head is reviewed afresh
// (the owner's word).
func reviewAgain(ctx context.Context, path, repo, pull, all string) error {
	if all != "" && all != "all" {
		return fmt.Errorf("review-again: the third word is all, or nothing; got %q", all)
	}
	n, err := strconv.Atoi(strings.TrimPrefix(pull, "#"))
	if err != nil || n <= 0 {
		return fmt.Errorf("review-again: %q is not a pull request number", pull)
	}
	s, err := deploymentStore(ctx, path)
	if err != nil {
		return err
	}
	defer s.Close()
	msg, err := reviews.Again(ctx, s, repo, n, all == "all")
	if err == nil {
		fmt.Println(msg)
	}
	return err
}

// wouldWrite prints what the deployment holds: the writes it decided on outside its scope.
func wouldWrite(ctx context.Context, path, repo string) error {
	s, err := deploymentStore(ctx, path)
	if err != nil {
		return err
	}
	defer s.Close()
	held, err := scope.WouldWrite(ctx, s, repo)
	if err != nil {
		return err
	}
	scope.Print(os.Stdout, held)
	return nil
}

// migrate runs the migrations as the database's owner, into the schema of the configuration file
// at cfgPath ("" for public), and says what it applied.
func migrate(ctx context.Context, ownerURL, cfgPath string) error {
	if ownerURL == "" {
		return errors.New("migrate: DATABASE_OWNER_URL is not set")
	}
	var session store.Session
	if cfgPath != "" {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return err
		}
		session.Schema = cfg.Store.Postgres.Schema
	}
	s, err := store.Open(ctx, ownerURL)
	if err != nil {
		return err
	}
	defer s.Close()
	applied, err := s.WithSession(session).Migrate(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("migrate: applied %v; schema at version %d\n", applied, store.LatestVersion())
	return nil
}

func serve(path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	url, err := cfg.DatabaseURL()
	if err != nil {
		return err
	}
	token, err := cfg.GitHubToken()
	if err != nil {
		return err
	}
	var notifier notify.Notifier
	if nurl, err := cfg.NotifyURL(); err != nil {
		return err // configured, so its notices matter: no start without them
	} else if nurl != "" {
		notifier = notify.Alertmanager{URL: nurl, Service: cfg.Notifier.Alertmanager.Service}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	s, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	closeStore := true // not at the deadline: closing waits for connections still in use
	defer func() {
		if closeStore {
			s.Close()
		}
	}()
	s = s.WithSession(cfg.Session())
	// Step 1: refuse to run on a schema other than the one this build expects, or on one that
	// belongs to another deployment.
	if err := s.CheckSchema(ctx); err != nil {
		return err
	}
	if err := s.ClaimDeployment(ctx); err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	a, err := build(cfg, s, github.New(token, github.Options{BaseURL: cfg.Tracker.GitHub.APIURL, Worker: cfg.Tracker.GitHub.Worker}), notifier, logger)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Server.Listen, ReadHeaderTimeout: 10 * time.Second,
		Handler: rootHandler(cfg.Server.Listen, mcpserver.Handler(s, logger, version, cfg.Server.Listen,
			mcpserver.ClaimTools(a.claims, logger), mcpserver.IntakeTools(a.intake, logger)),
			mcpserver.ReviewHandler(s, logger, version, cfg.Server.Listen, cfg.Tracker.GitHub.IsPublic), a.runnerAPI)}
	statusSrv, err := statusServer(cfg, s, os.Getenv("WEB_DIR"), logger)
	if err != nil {
		return err
	}
	served := make(chan error, 2)
	go func() { served <- srv.ListenAndServe() }()
	if statusSrv != nil {
		// The page never takes the coordinator down with it: a port that cannot be had is logged.
		go func() {
			if err := statusSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("coordinator: the status page cannot listen; the coordinator goes on without it", "err", err)
			}
		}()
		logger.Info("coordinator: status page listens", "addr", cfg.Server.StatusListen)
	}
	logger.Info("coordinator listens", "addr", cfg.Server.Listen, "version", version,
		"deployment", cfg.Coordinator.Deployment, "schema", s.Session().Schema, "write_scope", s.Session().WriteScope)

	ran := make(chan struct{})
	go func() { a.run(ctx); close(ran) }()

	select {
	case err = <-served: // could not listen
		stop()
	case <-ctx.Done():
	}
	// Graceful stop: no new MCP calls (those in progress finish), the leader's parts stop (an
	// outbox row in flight is handed back as outcome unknown), the leader lease is released.
	// Claims and their sessions are kept (DESIGN §6).
	logger.Info("coordinator: shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownDeadline)
	defer cancel()
	if serr := srv.Shutdown(sctx); serr != nil {
		logger.Warn("coordinator: MCP shutdown", "err", serr)
	}
	if statusSrv != nil {
		if serr := statusSrv.Shutdown(sctx); serr != nil {
			logger.Warn("coordinator: status page shutdown", "err", serr)
		}
	}
	select {
	case <-ran:
		if lerr := s.LeaveDeployment(sctx); lerr != nil {
			logger.Warn("coordinator: marking the deployment stopped", "err", lerr)
		}
	case <-sctx.Done():
		closeStore = false
		return errors.Join(err, errors.New("coordinator: parts still running at the shutdown deadline"))
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// runRunner runs the runner (DESIGN §9) as the user it is started by: the owner.
func runRunner(path string) error {
	cfg, err := config.LoadRunner(path)
	if err != nil {
		return err
	}
	if err := runner.PushCheck(cfg.PushCheck).CheckDenyList(); err != nil {
		return fmt.Errorf("runner config %s: %w", path, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	readFile := func(p string) func() (string, error) {
		return func() (string, error) {
			b, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			t := strings.TrimSpace(string(b))
			if t == "" {
				return "", fmt.Errorf("%s is empty", p)
			}
			return t, nil
		}
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	tools := map[string]runner.Tool{}
	if c := cfg.Claude; c != nil {
		tools["claude"] = &runner.Claude{Command: c.Command, Tmux: c.Tmux, Socket: c.TmuxSocket, Self: self, StateDir: cfg.StateDir,
			MCPURL: strings.TrimRight(cfg.URL, "/") + "/mcp", MCPToken: readFile(c.MCPTokenFile),
			GitHubToken: readFile(cfg.GitHubTokenFile), EndGrace: c.EndGrace.Duration, Run: runner.Exec, Home: home, ReviewDirs: c.ReviewDirs, TrustFile: filepath.Join(home, ".claude.json"),
			StartWatch: 20 * time.Second, Log: logger}
	}
	if c := cfg.Codex; c != nil {
		tools["codex"] = &runner.Codex{Socket: c.Socket, MCPURL: strings.TrimRight(cfg.URL, "/") + "/mcp",
			MCPToken: readFile(c.MCPTokenFile), GitHubToken: readFile(cfg.GitHubTokenFile),
			Servers: runner.CodexServers(runner.ExecStdout, "codex")}
	}
	var proposer runner.Proposer
	if p := cfg.Proposer; p != nil {
		proposer = &runner.ClaudeProposer{Command: p.Command, User: p.User, Model: p.Model, Timeout: p.Timeout.Duration}
	}
	r := &runner.Runner{Proposer: proposer, URL: cfg.URL, Token: readFile(cfg.TokenFile), Tools: tools, Worktrees: cfg.Worktrees,
		Checkouts: cfg.Checkouts, StateDir: cfg.StateDir, Git: runner.Exec, Interval: cfg.Interval.Duration,
		Self: self, PushCheck: runner.PushCheck(cfg.PushCheck), Log: logger, Sccache: runner.FindSccache(home)}
	if cfg.BuildHost != nil {
		r.BuildHost = cfg.BuildHost
		r.ConfigPath, err = filepath.Abs(path) // sessions start in their own worktrees
		if err != nil {
			return err
		}
	}
	if cfg.GitHubTokenFile != "" {
		gh := &http.Client{Timeout: 30 * time.Second}
		r.WorkerTokenExpiry = func(ctx context.Context) (time.Time, error) {
			return runner.TokenExpiry(ctx, gh, "https://api.github.com", readFile(cfg.GitHubTokenFile))
		}
	}
	r.Log.Info("runner: started", "coordinator", cfg.URL, "tools", len(tools))
	err = r.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// runnerHook is a worker's hook: Claude Code's SessionEnd records why the session ended and its
// Stop whether background work is left; git's pre-push checks what a push to a public repository
// would publish.
func runnerHook(event, stateDir string) error {
	if event == "pre-push" {
		return runner.PrePushHook(context.Background(), stateDir, ".", os.Getenv("PUSH_REMOTE"), os.Stdin)
	}
	hooks := map[string]func(string, []byte) error{"session-end": runner.Hook, "stop": runner.StopHook}
	hook, ok := hooks[event]
	if !ok {
		return fmt.Errorf("runner-hook: unknown event %q", event)
	}
	in, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	return hook(stateDir, in)
}

// resolveVersion returns linked when it was set at build time. Otherwise it returns the main
// module's version from the build information, which `go install …@vX.Y.Z` records and a local
// build leaves empty or "(devel)"; failing that, linked ("dev").
func resolveVersion(linked string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if linked != "dev" {
		return linked
	}
	if info, ok := readBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return linked
}
