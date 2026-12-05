package dispatch

import (
	"strings"
	"testing"
)

// The worker's prompt: the claim it holds, the reuse search before new code, and the PR's
// description with Closes, Agent and Reused.
func TestPrompt(t *testing.T) {
	p := Prompt(Payload{Agent: "claude-worker", Repo: "acme/coordinator", Issue: 85, Title: "x", Branch: "85-x",
		ClaimID: "c1", Fence: 7}, `rules.md ("Through the coordinator")`, "s1")
	for _, want := range []string{"claim_id c1, fence 7", "Do not call claim_next", "look for one that already does the job",
		"gh pr list --repo acme/coordinator", "gh pr diff <n> --repo acme/coordinator", "split a part out of a function rather than copying it",
		`"Closes #85"`, `"Agent: claude-worker"`, `"Reused: "`, "Never call end_session",
		`Work as rules.md ("Through the coordinator") says:`} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
}

// Without rules besides AGENTS.md, a worker works by the repository's AGENTS.md alone.
func TestPromptWithoutRules(t *testing.T) {
	p := Prompt(Payload{Agent: "claude-worker", Repo: "acme/coordinator", Issue: 85, Branch: "85-x"}, "", "s1")
	if !strings.Contains(p, "Work as the repository's AGENTS.md says:\n") {
		t.Errorf("prompt:\n%s", p)
	}
}
