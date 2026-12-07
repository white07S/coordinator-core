package reviews

import (
	"strings"
	"testing"
)

// In a public repository the posted review names no reviewer, model or session; elsewhere it does.
func TestReviewBodyInAPublicRepository(t *testing.T) {
	r := review{repo: "acme/lib", head: "abc", round: 1, author: "claude", reviewer: "codex", model: "model-x", session: "s-1"}
	body := reviewBody(r, "clean", "go test ./...", "", nil, nil, nil, nil, "", true)
	for _, never := range []string{"codex", "claude", "model-x", "s-1", "Reviewer:"} {
		if strings.Contains(body, never) {
			t.Errorf("public review names %q:\n%s", never, body)
		}
	}
	if !strings.Contains(body, "Independent review, round 1") {
		t.Errorf("public review:\n%s", body)
	}
	if body := reviewBody(r, "clean", "", "", nil, nil, nil, nil, "", false); !strings.Contains(body, "Reviewer: codex (model-x), session s-1") {
		t.Errorf("private review:\n%s", body)
	}
}
