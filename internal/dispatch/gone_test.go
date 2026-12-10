package dispatch_test

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/runner"
)

// processTool runs each session as a process of its own. Stop only asks, as a worker's exit does:
// the session is alive until its process has ended.
type processTool struct {
	t        *testing.T
	sessions map[string]*exec.Cmd
	exited   map[string]chan struct{}
	asked    []string
}

func (p *processTool) Start(_ context.Context, s runner.Spec) (runner.Handle, error) {
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	p.sessions[s.SessionID], p.exited[s.SessionID] = cmd, done
	p.t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return runner.Handle{}, nil
}

func (p *processTool) Status(_ context.Context, id string, _ runner.Handle) (runner.State, error) {
	select {
	case <-p.exited[id]:
		return runner.State{Reason: "session ended: exit"}, nil
	default:
		return runner.State{Alive: true, Activity: "busy"}, nil
	}
}

func (p *processTool) Stop(_ context.Context, id string, h runner.Handle) (runner.Handle, error) {
	p.asked = append(p.asked, id)
	return h, nil
}

// A paused session's process ends: the runner's next round reports it gone, and its claim holds no
// files any more.
func TestPausedProcessGone(t *testing.T) {
	w := dispatch.NewRunnerWorld(t)
	w.API.AgentOf = func(context.Context, string) (string, error) { return w.API.RunnerAgent, nil }
	srv := httptest.NewServer(w.API)
	t.Cleanup(srv.Close)
	tool := &processTool{t: t, sessions: map[string]*exec.Cmd{}, exited: map[string]chan struct{}{}}
	trees := t.TempDir()
	r := &runner.Runner{URL: srv.URL, Token: func() (string, error) { return "runner-token", nil },
		Tools: map[string]runner.Tool{"claude": tool}, Worktrees: trees, Checkouts: map[string]string{w.Repo: "/co"},
		StateDir: t.TempDir(),
		Git: func(_ context.Context, _ []string, _ string, args ...string) ([]byte, error) {
			if line := strings.Join(args, " "); strings.Contains(line, "worktree add") {
				for _, a := range args {
					if strings.HasPrefix(a, trees) {
						return nil, os.MkdirAll(a, 0o755)
					}
				}
			}
			return nil, nil
		}}
	round := func() {
		t.Helper()
		if err := r.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	w.Issue(40, false)
	w.Round()
	round() // the runner starts the session
	if len(tool.sessions) != 1 {
		t.Fatalf("%d sessions started", len(tool.sessions))
	}
	w.Issue(41, true)
	w.Round() // the pause
	round()   // the runner asks the session to end
	if !w.Paused() || len(tool.asked) == 0 {
		t.Fatalf("paused %v, asked to end %v", w.Paused(), tool.asked)
	}
	if n := w.Held(); n != 1 {
		t.Fatalf("%d claims hold files while the process runs", n)
	}
	id := tool.asked[0]
	if err := tool.sessions[id].Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-tool.exited[id]
	round()
	if n := w.Held(); n != 0 {
		t.Fatalf("%d claims hold files after the process ended and one runner round", n)
	}
}
