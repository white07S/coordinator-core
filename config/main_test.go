package config

import (
	"os"
	"testing"
)

// The example configuration reads a repositories file, which a checkout of this
// repository does not have: the tests read a copy in its shape.
func TestMain(m *testing.M) {
	os.Setenv(GitHubFileEnv, "testdata/github.json")
	os.Exit(m.Run())
}
