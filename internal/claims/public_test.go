package claims

import "testing"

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
	if s.who("acme/lib", "claude-worker") != "the agent" || s.who("acme/shop", "claude-worker") != "claude-worker" {
		t.Fatal("who")
	}
}
