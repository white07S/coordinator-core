package claims

import (
	"strings"
	"testing"
)

// In a public repository the claim comment names no agent; elsewhere it does.
func TestClaimedComment(t *testing.T) {
	s := &Service{Public: func(repo string) bool { return repo == "acme/lib" }}
	if got := s.claimedComment("acme/lib", "claude-worker"); got != "Claimed: work on this issue has started." {
		t.Errorf("public: %q", got)
	}
	if got := s.claimedComment("acme/shop", "claude-worker"); got != "Claimed by claude-worker" {
		t.Errorf("private: %q", got)
	}
	if got := (&Service{}).claimedComment("acme/lib", "claude-worker"); got != "Claimed by claude-worker" {
		t.Errorf("no public list: %q", got)
	}
}

// IsPublic is the one rule every commenting module asks; a nil service or list means none is.
func TestIsPublic(t *testing.T) {
	s := &Service{Public: func(repo string) bool { return repo == "acme/lib" }}
	if !s.IsPublic("acme/lib") || s.IsPublic("acme/shop") || (&Service{}).IsPublic("acme/lib") || (*Service)(nil).IsPublic("acme/lib") {
		t.Fatal("IsPublic")
	}
	if s.Who("acme/lib", "claude-worker") != "the agent" || s.Who("acme/shop", "claude-worker") != "claude-worker" {
		t.Fatal("who")
	}
}

// The hand-off comment names no agent or token in a public repository.
func TestHandoffCommentInAPublicRepository(t *testing.T) {
	s := &Service{Public: func(repo string) bool { return repo == "acme/lib" }}
	sha := "0123456789abcdef"
	if got := s.handoffComment("acme/lib", "claude-worker", sha, "4-x"); strings.Contains(got, "claude-worker") || strings.Contains(got, "token") {
		t.Errorf("public: %q", got)
	}
	if got := s.handoffComment("acme/shop", "claude-worker", sha, "4-x"); !strings.HasPrefix(got, "claude-worker committed 0123456789ab") {
		t.Errorf("private: %q", got)
	}
}
