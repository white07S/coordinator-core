package sweeps

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github/fake"
)

func (e *env) close(ref issueRef) {
	e.edit(ref, func(is *fake.Issue) {
		now := time.Now()
		is.State, is.ClosedAt, is.UpdatedAt = "closed", &now, now
	})
}

func (e *env) blocked(ref issueRef, want bool) {
	e.t.Helper()
	if got := e.f.Issue(ref.repo, ref.number); slices.Contains(got.Labels, "blocked") != want {
		e.t.Fatalf("labels %v, want blocked %v", got.Labels, want)
	}
}

// blockedBy is a complete Task form naming ref under "Blocked by".
func blockedBy(ref issueRef) string {
	return strings.Replace(validBody, "### Blocked by\n\nnone", "### Blocked by\n\n"+ref.String(), 1)
}

func TestUnblocksByTextBlocker(t *testing.T) {
	e := newEnv(t)
	blocker := e.add(e.repos[1], validBody)
	task := e.add(e.repos[0], blockedBy(blocker), "blocked")
	e.poll()
	e.sweep()
	e.drain()
	e.blocked(task, true)

	e.close(blocker)
	e.poll()
	e.sweep()
	e.drain()
	e.blocked(task, false)
	got := e.f.Issue(task.repo, task.number).Comments
	if len(got) != 1 || !strings.Contains(got[0].Body, "Unblocked by "+blocker.String()) {
		t.Fatalf("comments: %+v", got)
	}
}

func TestOpenTextBlockerKeepsBlockedDespiteClosedLink(t *testing.T) {
	e := newEnv(t)
	old := e.add(e.repos[0], validBody)
	moved := e.add(e.repos[1], validBody)
	task := e.add(e.repos[0], blockedBy(moved), "blocked")
	e.link(task, old)
	e.poll()
	e.close(old)
	e.poll()
	e.sweep()
	e.drain()
	e.blocked(task, true)

	e.close(moved)
	e.poll()
	e.sweep()
	e.drain()
	e.blocked(task, false)
}
