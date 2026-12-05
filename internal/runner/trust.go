package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Claude Code asks "do you trust this folder?" before an interactive session starts in a
// repository it has not been told to trust, and waits there: a worker would sit at that prompt
// unseen. Trust is recorded per git root in ~/.claude.json (projects[<root>]
// .hasTrustDialogAccepted), and a worktree counts as its main checkout. Neither a flag nor a
// setting skips the dialog for an interactive session, and the file is rewritten by running
// Claude processes, so the runner only reads it: the owner trusts each checkout once, by
// opening `claude` there and accepting.

// TrustRoot is the folder Claude Code keys trust on for dir: the main checkout of the
// repository dir belongs to (a worktree's .git file names its common directory), or dir itself.
func TrustRoot(dir string) (string, error) {
	gitPath := filepath.Join(dir, ".git")
	st, err := os.Stat(gitPath)
	if err != nil || st.IsDir() {
		return filepath.Clean(dir), nil // a checkout (or no repository): itself
	}
	b, err := os.ReadFile(gitPath)
	if err != nil {
		return "", err
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s: not a .git file", gitPath)
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	// <checkout>/.git/worktrees/<name>: the checkout is three levels up. Any other .git file (a
	// submodule's, a --separate-git-dir clone's) makes dir its own root, as Claude Code takes it.
	if filepath.Base(filepath.Dir(gitdir)) != "worktrees" {
		return filepath.Clean(dir), nil
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(gitdir))), nil
}

// ClaudeTrusts says whether Claude Code trusts dir's repository, per configFile
// (~/.claude.json); the error says how to trust it when it does not.
func ClaudeTrusts(configFile, dir string) error {
	root, err := TrustRoot(dir)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("reading Claude Code's trust record: %w", err)
	}
	var cfg struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("reading Claude Code's trust record %s: %w", configFile, err)
	}
	if !cfg.Projects[root].HasTrustDialogAccepted {
		return fmt.Errorf("Claude Code does not trust %s yet, so a worker there would stop at the trust prompt: "+
			"as the owner, run `claude` once in %s and accept", root, root)
	}
	return nil
}
