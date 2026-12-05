package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/splits"
)

const answer = "Here it is [see below]:\n```json\n[{\"title\":\"One\",\"goal\":\"g\",\"done_when\":\"- [ ] a\",\"size\":\"S\",\"type\":\"feature\"}," +
	"{\"title\":\"Two\",\"goal\":\"g\",\"done_when\":\"- [ ] b\",\"size\":\"M\",\"type\":\"chore\"}]\n```"

// A text-only call: no built-in tools, no MCP servers, an empty folder, the issue on stdin; the
// JSON array found in the answer, past a bracket in prose, and checked.
func TestClaudeProposer(t *testing.T) {
	var gotArgs []string
	var gotStdin, gotDir string
	p := &ClaudeProposer{Command: "claude", Model: "sonnet", Exec: func(_ context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
		gotArgs, gotStdin, gotDir = append([]string{name}, args...), stdin, dir
		return []byte(answer), nil
	}}
	tasks, err := p.Propose(context.Background(), splits.Job{Repo: "o/r", Issue: 7, Title: "Big", Body: "All of it"})
	if err != nil || len(tasks) != 2 || tasks[1].Title != "Two" {
		t.Fatalf("%v %+v", err, tasks)
	}
	i := slices.Index(gotArgs, "--tools")
	if i < 0 || gotArgs[i+1] != "" || !slices.Contains(gotArgs, "--strict-mcp-config") || !slices.Contains(gotArgs, "-p") ||
		slices.Contains(gotArgs, "--mcp-config") || !strings.Contains(strings.Join(gotArgs, " "), "--model sonnet") {
		t.Fatalf("not a text-only call: %q", gotArgs)
	}
	if !strings.Contains(gotDir, "split-") || !strings.Contains(gotStdin, "o/r#7): Big") || !strings.Contains(gotStdin, "All of it") {
		t.Errorf("dir %q, prompt %q", gotDir, gotStdin)
	}
	// As the drafter's own user: through sudo, never the owner's folder.
	p.User = "coord-drafter"
	if _, err := p.Propose(context.Background(), splits.Job{Repo: "o/r", Issue: 7, Title: "Big", Body: "All of it"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotArgs[:7], " ") != "sudo -n -u coord-drafter -H -- claude" || gotDir != "/" || !slices.Contains(gotArgs, "--strict-mcp-config") {
		t.Fatalf("not as the drafter: %q in %q", gotArgs, gotDir)
	}
	p.User = ""
	if _, err := parseTasks("no json here"); err == nil {
		t.Error("an answer without JSON accepted")
	}
	if _, err := parseTasks(`[{"title":"only one","goal":"g","done_when":"- [ ] a","size":"S","type":"bug"}]`); err == nil {
		t.Error("a split of one accepted")
	}
	p.Exec = func(context.Context, string, string, string, ...string) ([]byte, error) {
		return nil, errors.New("claude: not logged in")
	}
	if _, err := p.Propose(context.Background(), splits.Job{}); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("%v", err)
	}
}

type proposer struct {
	jobs    []splits.Job
	release chan struct{}
}

func (p *proposer) Propose(_ context.Context, j splits.Job) ([]splits.SubTask, error) {
	p.jobs = append(p.jobs, j)
	if p.release != nil {
		<-p.release
	}
	return []splits.SubTask{{Title: "a"}}, nil
}

// A draft runs beside the rounds: the runner says it can draft only when idle, reports sessions
// while drafting, and sends the draft with a later sync; a runner without a proposer never asks.
func TestRunnerProposes(t *testing.T) {
	f := newFixture(t)
	p := &proposer{release: make(chan struct{})}
	f.r.Proposer = p
	f.co.proposals = []splits.Job{{Repo: "o/r", Issue: 7, Title: "Big"}}
	f.round(t)
	if got := f.co.got; len(got) != 1 || !got[0].Drafts {
		t.Fatalf("first sync: %+v", got)
	}
	f.co.got = nil
	f.round(t) // drafting: the round goes on, says it cannot draft now
	if got := f.co.got; len(got) != 1 || got[0].Drafts || len(got[0].Proposals) != 0 {
		t.Fatalf("while drafting: %+v", got)
	}
	close(p.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.co.got = nil
		f.round(t)
		if len(f.co.got) > 0 && len(f.co.got[0].Proposals) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the draft never reported")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rep := f.co.got[0].Proposals[0]; rep.Issue != 7 || rep.Tasks[0].Title != "a" {
		t.Fatalf("%+v", rep)
	}
	g := newFixture(t)
	g.round(t)
	if got := g.co.got; len(got) != 1 || got[0].Drafts {
		t.Fatalf("no proposer, yet it asks for drafts: %+v", got)
	}
}
