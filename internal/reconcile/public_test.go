package reconcile

import (
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/claims"
)

// The owner-edit and two-owners comments name no agent in a public repository.
func TestCommentsInAPublicRepository(t *testing.T) {
	r := &Reconciler{Claims: &claims.Service{Public: func(repo string) bool { return repo == "acme/lib" }}}
	pub := &field{repo: "acme/lib", claim: &openClaim{agent: "claude-worker"}}
	priv := &field{repo: "acme/shop", claim: &openClaim{agent: "claude-worker"}}
	if got := r.releasedComment(pub, "removed the owner:claude-worker label"); strings.Contains(got, "claude") {
		t.Errorf("public: %q", got)
	}
	if got := r.releasedComment(priv, "removed the owner:claude-worker label"); !strings.Contains(got, "the claim of claude-worker ended") {
		t.Errorf("private: %q", got)
	}
	if got := r.ownersComment("acme/lib", []string{"owner:claude", "owner:codex"}); strings.Contains(got, "claude") {
		t.Errorf("public: %q", got)
	}
	if got := r.ownersComment("acme/shop", []string{"owner:claude", "owner:codex"}); !strings.Contains(got, "owner:claude and owner:codex") {
		t.Errorf("private: %q", got)
	}
}
