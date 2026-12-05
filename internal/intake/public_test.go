package intake

import (
	"strings"
	"testing"
)

// A given-up link's reason stays out of a public repository.
func TestGivenUpInAPublicRepository(t *testing.T) {
	if got := givenUp("Blocked by #3", "refused for claude-worker", true); strings.Contains(got, "claude-worker") || !strings.Contains(got, "Blocked by #3") {
		t.Errorf("public: %q", got)
	}
	if got := givenUp("Blocked by #3", "refused for claude-worker", false); !strings.Contains(got, "refused for claude-worker") {
		t.Errorf("private: %q", got)
	}
}
