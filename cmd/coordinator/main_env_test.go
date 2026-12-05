package main

import (
	"os"
	"testing"

	"github.com/white07S/coordinator-core/config"
)

// The example configuration reads a repositories file, which a checkout of this
// repository does not have: the tests read a copy in its shape.
func TestMain(m *testing.M) {
	os.Setenv(config.GitHubFileEnv, "../../config/testdata/github.json")
	os.Exit(m.Run())
}
