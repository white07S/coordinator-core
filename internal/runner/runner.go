// Package runner runs worker sessions for the coordinator (DESIGN §9): the half that
// acts. It runs as the owner on its machine (the logins, tmux and the Codex daemon are the owner's) and
// talks to the coordinator only through its API (dispatch.API): it reports what it did and what
// still runs, and takes the actions due.
//
// A Tool is one kind of worker, under the capability contract (DESIGN "Extension points"): it
// starts a session with a model and a prompt under the coordinator's session id, reports whether
// it is alive (the positive end signal is its process or thread being gone), and stops it; remote
// control is the tool's own.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/splits"
	"github.com/white07S/coordinator-core/prompts"
)

// Spec is a session to start.
type Spec struct {
	SessionID string
	Payload   dispatch.Payload
	Worktree  string // absolute path
	// Hooks is the git hooks folder of a session in a public repository (its pushes are checked).
	Hooks string
	// Keep the build command in the first message even when the prompt goes in a file.
	buildHint string
}

// Handle is what a tool keeps to find its session again (a tmux name, a thread id).
type Handle map[string]string

// State is a session as its tool sees it.
type State struct {
	Alive    bool
	Activity string // busy, idle, waiting (turn ended, background work left) or ""
	Reason   string // why it ended, when known
	Dialog   string // the title of a dialog its pane is held at (Claude), or ""
	// DialogUnknown: its pane could not be read this round (the coordinator keeps what it knew).
	DialogUnknown bool
}

// Discoverer is a tool that can list the sessions it runs (by the coordinator's session id),
// so the runner can adopt one it lost track of.
type Discoverer interface {
	Discover(ctx context.Context) (map[string]Handle, error)
}

// Tool is one kind of worker.
type Tool interface {
	Start(ctx context.Context, s Spec) (Handle, error)
	Status(ctx context.Context, sessionID string, h Handle) (State, error)
	Stop(ctx context.Context, sessionID string, h Handle) (Handle, error) // asks it to end; the handle may record when
}

// Run executes a command (os/exec in production; a fake in tests).
type Run func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)

// Exec runs a command for real, adding env to the runner's own environment.
func Exec(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, firstArg(args), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// ExecStdout runs a command for real and returns its standard output only (a warning on standard
// error does not spoil a JSON answer). Its error never carries the output.
func ExecStdout(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s failed", name, firstArg(args))
	}
	return out, nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// session is one session the runner started, as it keeps it.
type session struct {
	Provider string           `json:"provider"`
	Handle   Handle           `json:"handle"`
	Payload  dispatch.Payload `json:"payload"`
	Worktree string           `json:"worktree"`
}

// Runner is the loop.
type Runner struct {
	URL       string // the coordinator's base URL
	Token     func() (string, error)
	Tools     map[string]Tool // by provider
	Worktrees string
	Checkouts map[string]string // repository -> its checkout
	StateDir  string
	Git       Run
	Client    *http.Client
	Interval  time.Duration
	Log       *slog.Logger
	// WorkerTokenExpiry says when the workers' GitHub token expires (nil: not asked). It is asked
	// every six hours and sent with the next sync, so the coordinator can warn the owner ahead.
	WorkerTokenExpiry func(context.Context) (time.Time, error)
	// Reproduce runs a reviewer's reproducer in dir with env added, and gives its exit
	// code and output; nil: exec, within ReproTimeout (default 15 minutes).
	Reproduce    func(ctx context.Context, dir string, env, args []string) (int, string, error)
	ReproTimeout time.Duration

	// Self is this program, for the pre-push hook of sessions in public repositories, which
	// checks their pushes for what PushCheck says.
	Self       string
	PushCheck  PushCheck
	BuildHost  *config.BuildHost
	ConfigPath string // absolute path of the runner's file for the build command

	// Sccache is the sccache command, which stops a worktree's server once the worktree is
	// removed; "": the machine has none.
	Sccache string

	// Proposer drafts the splits of size L issues; nil: this runner drafts none (each job
	// is answered so).
	Proposer Proposer

	mu        sync.Mutex
	expiryAt  time.Time                   // when WorkerTokenExpiry was last asked
	expiry    *dispatch.WorkerTokenReport // its answer, until sent
	sessions  map[string]*session
	done      []dispatch.DoneReport
	proposals []splits.Report

	rmu        sync.Mutex // the reproductions, which run beside the rounds
	reproOn    map[string]bool
	reproduced []dispatch.ReproResult

	// A draft runs beside the rounds (a model call takes minutes; the sessions are reported
	// meanwhile), one at a time; its report goes with the next sync.
	draftMu  sync.Mutex
	drafting bool
	drafted  []splits.Report
}

// Load reads the runner's state: the sessions it runs survive its restarts.
func (r *Runner) Load() error {
	r.sessions = map[string]*session{}
	b, err := os.ReadFile(filepath.Join(r.StateDir, "sessions.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &r.sessions)
}

func (r *Runner) save() error {
	if err := os.MkdirAll(r.StateDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r.sessions, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(r.StateDir, "sessions.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(r.StateDir, "sessions.json"))
}

// Run loops every Interval (default 15 s) until ctx ends.
func (r *Runner) Run(ctx context.Context) error {
	if r.sessions == nil {
		if err := r.Load(); err != nil {
			return err
		}
	}
	interval := r.Interval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := r.Round(ctx); err != nil && ctx.Err() == nil {
			r.log().Warn("runner: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// askExpiry asks for the worker token's expiry when six hours have passed since it last did. A
// failure is logged and asked again next time: the warning is a convenience, not a gate.
func (r *Runner) askExpiry(ctx context.Context) {
	if r.WorkerTokenExpiry == nil || time.Since(r.expiryAt) < 6*time.Hour {
		return
	}
	r.expiryAt = time.Now()
	t, err := r.WorkerTokenExpiry(ctx)
	if err != nil {
		r.log().Warn("runner: the worker token's expiry", "err", err)
		return
	}
	r.expiry = &dispatch.WorkerTokenReport{} // checked: no expiry unless it has one
	if !t.IsZero() {
		r.expiry.Expires = &t
	}
}

// Round adopts sessions it lost track of, reports, takes the actions due and does them, and
// reports their outcome at once (taking what that answer hands out too, a few times at most).
func (r *Runner) Round(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		if err := r.Load(); err != nil {
			return err
		}
	}
	r.discover(ctx)
	r.askExpiry(ctx)
	for i := 0; i < 4; i++ {
		reports, gone := r.reports(ctx)
		reproduced := r.takeReproduced()
		r.draftMu.Lock()
		r.proposals = append(r.proposals, r.drafted...)
		r.drafted = nil
		canDraft := r.Proposer != nil && !r.drafting
		r.draftMu.Unlock()
		resp, err := r.sync(ctx, dispatch.SyncRequest{Sessions: reports, Done: r.done, WorkerToken: r.expiry, Reproduced: reproduced,
			Proposals: r.proposals, Drafts: canDraft})
		if err != nil {
			r.putBackReproduced(reproduced)
			return err // the reports and outcomes are sent again next round
		}
		r.done, r.expiry, r.proposals = nil, nil, nil
		for _, x := range resp.Reproductions {
			r.reproduce(x)
		}
		for _, id := range gone { // the coordinator has recorded their end
			r.forget(id)
		}
		for _, id := range resp.Orphans {
			_ = r.stop(ctx, id) // logged; asked again while it is reported
		}
		for _, a := range resp.Actions {
			r.done = append(r.done, r.do(ctx, a))
		}
		if err := r.save(); err != nil {
			return err
		}
		for _, j := range resp.Proposals {
			r.startDraft(j)
		}
		if len(r.done) == 0 {
			return nil
		}
	}
	return nil // outcomes still to report go with the next round
}

// startDraft drafts a split beside the rounds; a job while one runs (the coordinator handed it
// out before learning so) is left: the coordinator hands it out again later.
func (r *Runner) startDraft(j splits.Job) {
	r.draftMu.Lock()
	defer r.draftMu.Unlock()
	if r.drafting {
		return
	}
	if r.Proposer == nil {
		r.drafted = append(r.drafted, r.propose(context.Background(), j))
		return
	}
	r.drafting = true
	go func() {
		rep := r.propose(context.Background(), j) // the proposer's own timeout bounds it
		r.draftMu.Lock()
		r.drafted = append(r.drafted, rep)
		r.drafting = false
		r.draftMu.Unlock()
	}()
}

// propose drafts a split, or says why there is none.
func (r *Runner) propose(ctx context.Context, j splits.Job) splits.Report {
	rep := splits.Report{Repo: j.Repo, Issue: j.Issue, Attempt: j.Attempt}
	if r.Proposer == nil {
		rep.Error = "this runner drafts no splits (no proposer in its configuration)"
		return rep
	}
	tasks, err := r.Proposer.Propose(ctx, j)
	if err != nil {
		rep.Error, rep.Unusable = err.Error(), errors.Is(err, splits.ErrUnusable)
		r.log().Warn("runner: no split drafted", "repo", j.Repo, "issue", j.Issue, "err", err)
		return rep
	}
	rep.Tasks = tasks
	return rep
}

// discover adopts the sessions a tool runs that the runner does not know (a crash between
// starting one and saving its state): reported, the coordinator keeps them or calls them orphans.
func (r *Runner) discover(ctx context.Context) {
	for provider, tool := range r.Tools {
		d, ok := tool.(Discoverer)
		if !ok {
			continue
		}
		found, err := d.Discover(ctx)
		if err != nil {
			r.log().Warn("runner: could not list sessions", "provider", provider, "err", err)
			continue
		}
		for id, h := range found {
			if _, known := r.sessions[id]; !known {
				r.log().Warn("runner: adopting a session it did not know", "session", id, "handle", h)
				r.sessions[id] = &session{Provider: provider, Handle: h}
			}
		}
	}
}

// forget drops a session reported gone, with its files (its settings hold tokens).
func (r *Runner) forget(id string) {
	delete(r.sessions, id)
	if uuidLike.MatchString(id) {
		_ = os.RemoveAll(filepath.Join(r.StateDir, "sessions", id))
	}
}

// reports is every session's state; gone are those that ended (forgotten once reported).
func (r *Runner) reports(ctx context.Context) ([]dispatch.SessionReport, []string) {
	var out []dispatch.SessionReport
	var gone []string
	for id, s := range r.sessions {
		tool, ok := r.Tools[s.Provider]
		if !ok {
			continue
		}
		st, err := tool.Status(ctx, id, s.Handle)
		if err != nil {
			r.log().Warn("runner: status unknown; not reported this round", "session", id, "err", err)
			continue
		}
		out = append(out, dispatch.SessionReport{SessionID: id, Alive: st.Alive, Activity: st.Activity, Reason: st.Reason,
			Dialog: st.Dialog, DialogUnknown: st.DialogUnknown})
		if !st.Alive {
			gone = append(gone, id)
		}
	}
	return out, gone
}

func (r *Runner) stop(ctx context.Context, id string) error {
	s, ok := r.sessions[id]
	if !ok {
		return nil
	}
	h, err := r.Tools[s.Provider].Stop(ctx, id, s.Handle)
	if err != nil {
		r.log().Warn("runner: could not stop a session", "session", id, "err", err)
		return err
	}
	s.Handle = h
	return nil
}

// do carries out one action. Each is idempotent: the coordinator hands an action out again when
// its outcome was not reported.
func (r *Runner) do(ctx context.Context, a dispatch.Action) dispatch.DoneReport {
	rep := dispatch.DoneReport{ID: a.ID}
	fail := func(retry bool, err error) dispatch.DoneReport {
		rep.Retry, rep.Error = retry, err.Error()
		r.log().Warn("runner: action failed", "kind", a.Kind, "session", a.SessionID, "retry", retry, "err", err)
		return rep
	}
	tool, ok := r.Tools[a.Payload.Provider]
	if !ok && a.Kind != "cleanup" {
		return fail(false, fmt.Errorf("no %q worker on this runner", a.Payload.Provider))
	}
	switch a.Kind {
	case "start":
		if s, ok := r.sessions[a.SessionID]; ok { // started before; the report was lost
			rep.OK, rep.Result = true, s.Handle
			return rep
		}
		worktree := r.worktree
		if a.Payload.Review != nil {
			worktree = r.reviewWorktree
		}
		wt, retry, err := worktree(ctx, a.Payload)
		if err != nil {
			return fail(retry, err)
		}
		spec := Spec{SessionID: a.SessionID, Payload: a.Payload, Worktree: wt}
		if r.BuildHost != nil {
			build := shellQuote(r.Self) + " build -config " + shellQuote(r.ConfigPath)
			spec.buildHint = "\n\n" + strings.ReplaceAll(prompts.Build, "{{build}}", build)
			spec.Payload.Prompt += spec.buildHint
		}
		if a.Payload.Public != nil && a.Payload.Review == nil {
			// Without its check a session in a public repository does not start.
			if spec.Hooks, err = installPushHooks(r.StateDir, r.Self, r.PushCheck); err != nil {
				return fail(true, fmt.Errorf("the pre-push check: %w", err))
			}
		}
		if a.Payload.Review == nil {
			// The folder of that name is then the project's, not the session's to use.
			tracked, err := r.tracksWorkerDir(ctx, wt)
			if err != nil {
				return fail(true, err)
			}
			if tracked {
				return fail(false, fmt.Errorf("the repository has files in %s, a worker's private folder", workerDir))
			}
			if err := r.makeWorkerDir(wt, a.Payload); err != nil {
				return fail(!errors.Is(err, errNotOurs), err)
			}
		}
		h, err := tool.Start(ctx, spec)
		if err != nil {
			return fail(false, err)
		}
		r.sessions[a.SessionID] = &session{Provider: a.Payload.Provider, Handle: h, Payload: a.Payload, Worktree: wt}
		if err := r.save(); err != nil { // at once: a crash now must not lose a running session
			r.log().Error("runner: could not save its state", "err", err)
		}
		rep.OK, rep.Result = true, h
	case "end":
		if err := r.stop(ctx, a.SessionID); err != nil {
			return fail(true, err) // asked again later
		}
		rep.OK = true // gone already, or asked to end: its report says when it is gone
	case "cleanup":
		remove := r.removeWorktree
		if a.Payload.Review != nil {
			remove = r.removeReviewWorktree
		}
		gone, err := remove(ctx, a.Payload)
		if err != nil {
			return fail(true, err)
		}
		// After the removal: no build can then start another in the worktree.
		r.stopSccache(ctx, filepath.Join(r.Worktrees, a.Payload.Worktree))
		if gone {
			if err := r.removeBuildJob(ctx, a.Payload.Worktree); err != nil {
				return fail(true, err)
			}
		}
		rep.OK = true
	default:
		return fail(false, fmt.Errorf("unknown action %q", a.Kind))
	}
	return rep
}

// worktree makes (or finds) the issue's worktree on the claim's branch. The branch is created on
// GitHub by the coordinator's outbox; until it arrives the start is retried.
func (r *Runner) worktree(ctx context.Context, p dispatch.Payload) (string, bool, error) {
	checkout, ok := r.Checkouts[p.Repo]
	if !ok {
		return "", false, fmt.Errorf("no checkout of %s on this runner", p.Repo)
	}
	if p.Worktree == "" || strings.ContainsAny(p.Worktree, "/\\") || p.Worktree == "." || p.Worktree == ".." || p.Branch == "" {
		return "", false, fmt.Errorf("bad worktree %q or branch %q", p.Worktree, p.Branch)
	}
	wt := filepath.Join(r.Worktrees, p.Worktree)
	if _, err := os.Stat(wt); err == nil {
		head, err := r.Git(ctx, nil, "git", "-C", wt, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return "", true, err
		}
		if got := strings.TrimSpace(string(head)); got != p.Branch {
			// Another claim's worktree (its cleanup not done yet), or one made by hand: retried,
			// and given up after the coordinator's attempts.
			return "", true, fmt.Errorf("the worktree %s is on %s, not %s", wt, got, p.Branch)
		}
		return wt, false, nil
	}
	_, _ = r.Git(ctx, nil, "git", "-C", checkout, "worktree", "prune") // a stale entry from a folder removed by hand
	if _, err := r.Git(ctx, nil, "git", "-C", checkout, "fetch", "-q", "origin", p.Branch); err != nil {
		return "", true, fmt.Errorf("the branch %s is not on GitHub yet: %w", p.Branch, err)
	}
	var err error
	if _, verr := r.Git(ctx, nil, "git", "-C", checkout, "rev-parse", "--verify", "-q", "refs/heads/"+p.Branch); verr == nil {
		_, err = r.Git(ctx, nil, "git", "-C", checkout, "worktree", "add", wt, p.Branch)
	} else {
		_, err = r.Git(ctx, nil, "git", "-C", checkout, "worktree", "add", "--track", "-b", p.Branch, wt, "origin/"+p.Branch)
	}
	return wt, err != nil, err // a lock or a stale entry: worth another try
}

// takeReproduced hands the finished reproductions to a sync; putBackReproduced keeps them for the
// next one when it failed.
func (r *Runner) takeReproduced() []dispatch.ReproResult {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	out := r.reproduced
	r.reproduced = nil
	return out
}

func (r *Runner) putBackReproduced(rs []dispatch.ReproResult) {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.reproduced = append(rs, r.reproduced...)
}

// reproduce runs a reproducer beside the rounds (a test run may take minutes): in a fresh
// detached worktree of the head, with a reviewer's environment (no GitHub token), no shell, and a
// time limit; then removes the worktree. Its outcome goes with the next sync.
func (r *Runner) reproduce(x dispatch.Reproduction) {
	r.rmu.Lock()
	if r.reproOn == nil {
		r.reproOn = map[string]bool{}
	}
	if r.reproOn[x.ID] {
		r.rmu.Unlock()
		return
	}
	r.reproOn[x.ID] = true
	r.rmu.Unlock()
	go func() {
		res := dispatch.ReproResult{ID: x.ID}
		timeout := r.ReproTimeout
		if timeout <= 0 {
			timeout = 15 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Minute)
		defer cancel()
		name := fmt.Sprintf("repro-%s-%d-%s", x.Repo[strings.LastIndex(x.Repo, "/")+1:], x.Pull, x.ID[:min(8, len(x.ID))])
		p := dispatch.Payload{Repo: x.Repo, Worktree: name, Review: &dispatch.ReviewSpec{Pull: x.Pull, Head: x.Head}}
		wt, _, err := r.reviewWorktree(ctx, p)
		if err != nil {
			res.Error = "the worktree: " + err.Error()
		} else {
			env := make([]string, 0, len(ReviewEnv()))
			for k, v := range ReviewEnv() {
				env = append(env, k+"="+v)
			}
			run := r.Reproduce
			if run == nil {
				run = execReproducer
			}
			rctx, rcancel := context.WithTimeout(ctx, timeout)
			res.Exit, res.Output, err = run(rctx, wt, env, x.Args)
			rcancel()
			if err != nil {
				res.Error = err.Error()
			}
			if _, err := r.removeReviewWorktree(ctx, p); err != nil {
				r.log().Warn("runner: reproduction worktree left", "worktree", wt, "err", err)
			}
		}
		r.rmu.Lock()
		delete(r.reproOn, x.ID)
		r.reproduced = append(r.reproduced, res)
		r.rmu.Unlock()
	}()
}

// execReproducer runs args (no shell) in dir, inside the sandbox (Sandboxed): its exit code and the
// end of its output. A command that could not start, ran out of time, or has no sandbox to run
// in is an error: it decides nothing, and the arbiter takes the finding.
func execReproducer(ctx context.Context, dir string, env, args []string) (int, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, "", err
	}
	wrapped, ok := Sandboxed(home, dir, "", "", args)
	if !ok {
		return 0, "", errors.New("no sandbox on this runner (bubblewrap is not installed): the pull request's code is not run")
	}
	cmd := exec.CommandContext(ctx, wrapped[0], wrapped[1:]...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	tail := string(out)
	if len(tail) > 3000 {
		tail = tail[len(tail)-3000:]
	}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return 0, tail, fmt.Errorf("it ran out of time: %w", ctx.Err())
	case errors.As(err, &exit):
		return exit.ExitCode(), tail, nil
	case err != nil:
		return 0, tail, err
	}
	return 0, tail, nil
}

// Sandboxed wraps a command that runs a pull request's code in bubblewrap: no network, its
// own process tree, the machine read-only, the owner's home replaced by an empty one (no keys,
// tokens or settings) but for the toolchains and module caches (read-only), and the worktree the
// only place it may write besides the two cache folders. goCache and cargoTarget are the folders
// for GOCACHE and CARGO_TARGET_DIR: absolute, existing, and writable from the sandbox, and nowhere
// else is written but the worktree. An empty one keeps that output in memory (a tmpfs, gone with
// the command). ok is false when bubblewrap is not installed: then it must not run.
func Sandboxed(home, worktree, goCache, cargoTarget string, args []string) (wrapped []string, ok bool) {
	return sandboxed(home, worktree, goCache, cargoTarget, args, sandboxExtra{})
}

// sandboxExtra is what the build agent's jobs need beyond Sandboxed.
type sandboxExtra struct {
	hide     string      // a folder replaced by an empty one, but for what is bound inside it
	writable string      // a further writable folder, holding goCache and cargoTarget
	dir      string      // the folder of the worktree the command starts in
	readOnly [][2]string // source and destination, mounted after the writable folders
	env      [][2]string // set last, so they win
}

func sandboxed(home, worktree, goCache, cargoTarget string, args []string, extra sandboxExtra) (wrapped []string, ok bool) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, false
	}
	// Every namespace of its own (no network, no abstract sockets, no other processes), and no
	// socket of the host: /run (the user's D-Bus and systemd, docker) is replaced by an empty one;
	// the environment is cleared (no bus address, no token).
	wrapped = []string{bwrap, "--die-with-parent", "--unshare-all", "--new-session", "--clearenv",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--tmpfs", "/run",
		"--tmpfs", "/var/tmp", "--tmpfs", home}
	for _, cache := range []string{"go", ".cargo", ".rustup", ".local/share/uv", ".cache/uv"} {
		p := filepath.Join(home, cache)
		wrapped = append(wrapped, "--ro-bind-try", p, p)
	}
	if extra.hide != "" {
		wrapped = append(wrapped, "--tmpfs", extra.hide)
	}
	wrapped = append(wrapped, "--bind", worktree, worktree, "--chdir", filepath.Join(worktree, extra.dir))
	if extra.writable != "" {
		wrapped = append(wrapped, "--bind", extra.writable, extra.writable)
	}
	for _, dir := range []*string{&goCache, &cargoTarget} {
		if *dir == "" {
			continue
		}
		wrapped = append(wrapped, "--bind", *dir, *dir)
	}
	if goCache == "" {
		goCache = "/tmp/go-build"
	}
	if cargoTarget == "" {
		cargoTarget = "/tmp/target"
	}
	wrapped = append(wrapped,
		"--setenv", "HOME", home, "--setenv", "PATH", ToolPath(home),
		"--setenv", "GOCACHE", goCache, "--setenv", "GOFLAGS", "-mod=readonly",
		"--setenv", "CARGO_TARGET_DIR", cargoTarget, "--setenv", "CARGO_NET_OFFLINE", "true",
		"--setenv", "RUSTC_WRAPPER", "", "--setenv", "CARGO_BUILD_RUSTC_WRAPPER", "")
	for _, m := range extra.readOnly {
		wrapped = append(wrapped, "--ro-bind", m[0], m[1])
	}
	for _, e := range extra.env {
		wrapped = append(wrapped, "--setenv", e[0], e[1])
	}
	wrapped = append(wrapped, "--")
	return append(wrapped, args...), true
}

// reviewWorktree makes a review's own worktree: new, detached at the pull request's head,
// never the worker's (no file, log or build output of the author's), with the base branch fetched
// so `git diff origin/<base>...HEAD` works. Found again only at the same head (a lost report).
func (r *Runner) reviewWorktree(ctx context.Context, p dispatch.Payload) (string, bool, error) {
	checkout, ok := r.Checkouts[p.Repo]
	if !ok {
		return "", false, fmt.Errorf("no checkout of %s on this runner", p.Repo)
	}
	rv := p.Review
	if !safeName(p.Worktree) || !(strings.HasPrefix(p.Worktree, "review-") || strings.HasPrefix(p.Worktree, "repro-")) ||
		!shaLike.MatchString(rv.Head) || rv.Pull <= 0 || (rv.Base != "" && !branchLike.MatchString(rv.Base)) {
		return "", false, fmt.Errorf("bad review worktree %q, head %q or base %q", p.Worktree, rv.Head, rv.Base)
	}
	wt := filepath.Join(r.Worktrees, p.Worktree)
	if _, err := os.Stat(wt); err == nil {
		head, err := r.Git(ctx, nil, "git", "-C", wt, "rev-parse", "HEAD")
		if err != nil {
			return "", true, err
		}
		if strings.TrimSpace(string(head)) != rv.Head {
			return "", false, fmt.Errorf("the worktree %s is not at %s", wt, rv.Head)
		}
		return wt, false, nil
	}
	_, _ = r.Git(ctx, nil, "git", "-C", checkout, "worktree", "prune")
	refs := []string{"-C", checkout, "fetch", "-q", "origin", fmt.Sprintf("refs/pull/%d/head", rv.Pull)}
	if rv.Base != "" {
		refs = append(refs, fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", rv.Base, rv.Base))
	}
	if _, err := r.Git(ctx, nil, "git", refs...); err != nil {
		return "", true, err
	}
	if _, err := r.Git(ctx, nil, "git", "-C", checkout, "cat-file", "-e", rv.Head+"^{commit}"); err != nil {
		return "", true, fmt.Errorf("the head %s is not fetched (a newer push?): %w", rv.Head, err)
	}
	_, err := r.Git(ctx, nil, "git", "-C", checkout, "worktree", "add", "--detach", wt, rv.Head)
	return wt, err != nil, err
}

// removeReviewWorktree removes a review's worktree, if it is still at the head it reviewed.
func (r *Runner) removeReviewWorktree(ctx context.Context, p dispatch.Payload) (gone bool, err error) {
	checkout, ok := r.Checkouts[p.Repo]
	if !ok || !safeName(p.Worktree) || !(strings.HasPrefix(p.Worktree, "review-") || strings.HasPrefix(p.Worktree, "repro-")) {
		return false, nil
	}
	wt := filepath.Join(r.Worktrees, p.Worktree)
	if _, err := os.Stat(wt); errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if head, err := r.Git(ctx, nil, "git", "-C", wt, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(string(head)) != p.Review.Head {
		r.log().Info("runner: review worktree left: not at the reviewed head", "worktree", wt)
		return false, nil
	}
	// The private folders first, by themselves: a test may leave read-only folders there, which
	// git cannot remove. (A link of that name is removed, never followed.)
	if err := removePrefixedTrees(wt, reviewDirPrefix); err != nil {
		return false, err
	}
	_, err = r.Git(ctx, nil, "git", "-C", checkout, "worktree", "remove", "--force", wt)
	return err == nil, err
}

func removePrefixedTrees(dir, prefix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			if err := removeTree(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	shaLike    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	branchLike = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// safeName: a folder name under the worktrees folder, never a path.
func safeName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\")
}

func (r *Runner) removeWorktree(ctx context.Context, p dispatch.Payload) (gone bool, err error) {
	checkout, ok := r.Checkouts[p.Repo]
	if !ok || !safeName(p.Worktree) {
		return false, nil // nothing of ours to remove
	}
	wt := filepath.Join(r.Worktrees, p.Worktree)
	if _, err := os.Stat(wt); errors.Is(err, os.ErrNotExist) {
		return true, r.forgetWorkerDir(p)
	}
	// Only the claim's own worktree: a later claim of the issue (or the owner) may use the path.
	if head, err := r.Git(ctx, nil, "git", "-C", wt, "rev-parse", "--abbrev-ref", "HEAD"); err != nil ||
		p.Branch == "" || strings.TrimSpace(string(head)) != p.Branch {
		r.log().Info("runner: worktree left: not on the claim's branch", "worktree", wt, "branch", p.Branch)
		return false, nil
	}
	// The private folder first, by itself, if the runner made it: a test may leave read-only
	// folders there, which git cannot remove.
	made, err := r.madeWorkerDir(p)
	if err != nil {
		return false, err
	}
	if made != nil {
		if err := removeTree(filepath.Join(wt, workerDir)); err != nil {
			return false, err
		}
	}
	if _, err := r.Git(ctx, nil, "git", "-C", checkout, "worktree", "remove", "--force", wt); err != nil {
		return false, err
	}
	return true, r.forgetWorkerDir(p)
}

// tracksWorkerDir reports whether git tracks anything at the worker's private folder in the
// worktree wt.
func (r *Runner) tracksWorkerDir(ctx context.Context, wt string) (bool, error) {
	out, err := r.Git(ctx, nil, "git", "-C", wt, "ls-files", "-z", "--", workerDir)
	// -z ends each name with a NUL, which no warning of git's has.
	return bytes.IndexByte(out, 0) >= 0, err
}

func (r *Runner) sync(ctx context.Context, req dispatch.SyncRequest) (dispatch.SyncResponse, error) {
	var resp dispatch.SyncResponse
	token, err := r.Token()
	if err != nil {
		return resp, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.URL, "/")+"/runner/v1/sync", bytes.NewReader(body))
	if err != nil {
		return resp, err
	}
	hreq.Header.Set("Authorization", "Bearer "+token)
	hreq.Header.Set("Content-Type", "application/json")
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(hreq)
	if err != nil {
		return resp, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		return resp, fmt.Errorf("sync: %s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return resp, json.NewDecoder(res.Body).Decode(&resp)
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}
