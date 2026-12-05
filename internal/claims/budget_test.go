package claims

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

var policy = budget.Policy{StaleAfter: 20 * time.Minute, Providers: map[string]budget.Limits{
	"claude": {Windows: []string{"weekly"}, Routine: 75, Urgent: 95},
	"codex":  {Windows: []string{"weekly"}, Routine: 65, Urgent: 95},
}}

// budgetWorld is a world on this package's own schema, where the readings are this test's alone.
func budgetWorld(t *testing.T) *world {
	t.Helper()
	w := newWorldOn(t, storetest.OpenSchema(t, "test_claims_budget"))
	w.exec(`delete from usage_readings`)
	w.exec(`delete from claims where state = 'working' and closed_at is null`) // an earlier test's leftovers
	p := policy
	w.svc.Budget = &p
	return w
}

func (w *world) usage(provider string, used float64) {
	w.exec(`insert into usage_readings (provider, window_name, window_minutes, used_percent, resets_at, measured_at)
		values ($1, 'weekly', 10080, $2, now() + interval '2 days', now())`, provider, used)
}

func (w *world) prefers(n int, provider string) {
	w.body(n, "### Goal\n\nx\n\n### Prefers\n\n"+provider+"\n\n### Model\n\n_No response_")
}

func (w *world) body(n int, body string) {
	w.exec(`update issues set body = $3 where repo = $1 and number = $2`, w.repo, n, body)
}

// TestBudgetGateSerialised (DESIGN §2): with an unknown Claude reading, 16 concurrent claims
// start exactly one Claude session.
func TestBudgetGateSerialised(t *testing.T) {
	w := budgetWorld(t)
	for n := 1; n <= 20; n++ {
		w.issue(n, "Todo", old, n)
	}
	agents := make([]string, 16)
	for i := range agents {
		agents[i] = w.agent("claude")
	}
	var mu sync.Mutex
	var got []Next
	var wg sync.WaitGroup
	for _, a := range agents {
		wg.Go(func() {
			next, err := w.svc.ClaimNext(context.Background(), a, "", uuid())
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			got = append(got, next)
			mu.Unlock()
		})
	}
	wg.Wait()
	claimed := 0
	for _, n := range got {
		if n.Claim != nil {
			claimed++
		} else if !strings.Contains(n.Reason, "one claude session at a time") {
			t.Errorf("reason: %q", n.Reason)
		}
	}
	if claimed != 1 {
		t.Fatalf("%d claims with an unknown reading", claimed)
	}
}

// At the routine limit only urgent issues are handed out, with the budget as the reason when
// there is none; at the urgent limit nothing.
func TestBudgetLimits(t *testing.T) {
	w := budgetWorld(t)
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	a := w.agent("codex")
	w.usage("codex", 72)
	if next := w.claim(a); next.Claim != nil || !strings.Contains(next.Reason, "codex at 72% of its weekly window (routine limit 65%); only urgent work") {
		t.Fatalf("routine at 72%%: %+v", next)
	}
	w.exec(`update issues set labels = array['urgent'] where repo = $1 and number = 2`, w.repo)
	if next := w.claim(a); next.Claim == nil || next.Claim.Issue != 2 {
		t.Fatalf("urgent at 72%%: %+v", next)
	}
	w.usage("codex", 96)
	b := w.agent("codex")
	w.exec(`update issues set labels = array['urgent'] where repo = $1 and number = 1`, w.repo)
	if next := w.claim(b); next.Claim != nil || !strings.Contains(next.Reason, "urgent limit 95%") {
		t.Fatalf("at 96%%: %+v", next)
	}
	c := w.agent("claude") // the other provider is not held back
	w.usage("claude", 10)
	if next := w.claim(c); next.Claim == nil || next.Claim.Issue != 1 {
		t.Fatalf("claude at 10%%: %+v", next)
	}
}

// An unassigned issue that prefers the other provider is left to it while it has budget, and
// taken when it has none; the owner's assignment wins over Prefers.
func TestBudgetPrefers(t *testing.T) {
	w := budgetWorld(t)
	w.issue(1, "Todo", old, 1)
	w.prefers(1, "claude")
	codex := w.agent("codex")
	w.usage("codex", 10)
	w.usage("claude", 20)
	if next := w.claim(codex); next.Claim != nil {
		t.Fatalf("took an issue that prefers claude while claude has budget: %+v", next)
	}
	if next := w.claim(codex); !strings.Contains(next.Reason, "issues that prefer claude are left to it while it has budget") {
		t.Fatalf("reason: %+v", next)
	}
	w.usage("claude", 75)
	if next := w.claim(codex); next.Claim == nil || next.Claim.Issue != 1 {
		t.Fatalf("claude at its limit: %+v", next)
	}
	w.issue(2, "Todo", old, 2, "owner:"+codex)
	w.prefers(2, "claude")
	w.usage("claude", 20)
	other := w.agent("codex")
	w.exec(`update issues set labels = array['owner:' || $2] where repo = $1 and number = 2`, w.repo, other)
	if next := w.claim(other); next.Claim == nil || next.Claim.Issue != 2 {
		t.Fatalf("the owner's assignment: %+v", next)
	}
}

// Only the form's own Prefers field counts: an example quoted earlier in the body does not, and
// an answer that is no provider is "any".
func TestBudgetPrefersReadsTheFormField(t *testing.T) {
	w := budgetWorld(t)
	w.usage("codex", 10)
	w.usage("claude", 20)
	w.issue(1, "Todo", old, 1)
	w.body(1, "### Context\n\nFor example:\n\n```\n### Prefers\n\ncodex\n```\n\n### Prefers\n\nclaude\n\n### Model\n\n_No response_")
	w.issue(2, "Todo", old, 2)
	w.body(2, "### Context\n\nsee ### Prefers\n\nclaude in another issue\n\n### Prefers\n\n_No response_\n")
	codex := w.agent("codex")
	next := w.claim(codex)
	if next.Claim == nil || next.Claim.Issue != 2 {
		t.Fatalf("codex: %+v", next)
	}
	if next := w.claim(w.agent("codex")); next.Claim != nil {
		t.Fatalf("issue 1 prefers claude (its form field), not codex (the example): %+v", next)
	}
}
