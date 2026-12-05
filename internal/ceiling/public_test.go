package ceiling

import (
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/claims"
)

// In a public repository the ceiling's comment shows no configured number; elsewhere it does.
func TestFixCeilingCommentInAPublicRepository(t *testing.T) {
	w := &Watch{Claims: &claims.Service{Public: func(repo string) bool { return repo == "acme/lib" }}}
	pub := w.fixCeilingComment(claim{repo: "acme/lib", size: "M"}, 3_000_000, 2_000_000)
	if strings.ContainsAny(pub, "0123456789") || !strings.Contains(pub, "stopped at the token ceiling") {
		t.Errorf("public: %q", pub)
	}
	if priv := w.fixCeilingComment(claim{repo: "acme/shop", size: "M"}, 3_000_000, 2_000_000); !strings.Contains(priv, "size M") {
		t.Errorf("private: %q", priv)
	}
}

// The wrap-up and stop comments: no numbers in a public repository.
func TestCeilingCommentsInAPublicRepository(t *testing.T) {
	w := &Watch{Claims: &claims.Service{Public: func(repo string) bool { return repo == "acme/lib" }}}
	pub, priv := claim{repo: "acme/lib", size: "S"}, claim{repo: "acme/shop", size: "S"}
	for _, s := range []string{w.wrapUpComment(pub, 9_000_000, 8_000_000), w.stoppedComment(pub, 9_000_000, 8_000_000, "")} {
		if strings.ContainsAny(s, "0123456789") {
			t.Errorf("public: %q", s)
		}
	}
	for _, s := range []string{w.wrapUpComment(priv, 9_000_000, 8_000_000), w.stoppedComment(priv, 9_000_000, 8_000_000, "")} {
		if !strings.Contains(s, "size S") {
			t.Errorf("private: %q", s)
		}
	}
}
