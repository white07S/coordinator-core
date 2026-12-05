package splits

import (
	"strings"
	"testing"
)

// A split's failure detail stays out of a public repository.
func TestSplitCommentsInAPublicRepository(t *testing.T) {
	c := &Creator{Public: func(repo string) bool { return repo == "acme/lib" }}
	if got := noSplitComment("sudo: a password is required", true); strings.Contains(got, "sudo") {
		t.Errorf("public: %q", got)
	}
	if got := noSplitComment("sudo: a password is required", false); !strings.Contains(got, "sudo") {
		t.Errorf("private: %q", got)
	}
	if got := c.stoppedComment("acme/lib", "similarity 0.93", []int{5}); strings.Contains(got, "0.93") || !strings.Contains(got, "#5") {
		t.Errorf("public: %q", got)
	}
	if got := c.stoppedComment("acme/shop", "similarity 0.93", []int{5}); !strings.Contains(got, "0.93") {
		t.Errorf("private: %q", got)
	}
}
