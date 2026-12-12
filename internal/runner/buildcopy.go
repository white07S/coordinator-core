package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/white07S/coordinator-core/config"
)

func buildTimeout(h *config.BuildHost) string {
	return strconv.Itoa(int(math.Ceil(h.ConnectTimeout.Seconds())))
}

// Both SSH connections use the pinned host key and only their own identity.
// The forced command on the host chooses the agent or the restricted copy.
func buildSSH(h *config.BuildHost, key string) []string {
	return []string{"-F", "/dev/null", "-T", "-p", strconv.Itoa(*h.Port), "-i", key,
		"-o", "IdentityAgent=none", "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + strconv.Quote(h.KnownHostsFile),
		"-o", "ConnectTimeout=" + buildTimeout(h), "-o", "ServerAliveInterval=" + buildTimeout(h), "-o", "ServerAliveCountMax=2"}
}

func buildCopy(ctx context.Context, h *config.BuildHost, args ...string) error {
	shell := append([]string{"ssh"}, buildSSH(h, h.CopyIdentityFile)...)
	// rsync -e takes one string. Inside quotes rsync accepts a doubled quote.
	for i, s := range shell {
		if strings.ContainsAny(s, " \t'\"") {
			shell[i] = "'" + strings.ReplaceAll(s, "'", "''") + "'"
		}
	}
	flags := []string{"-e", strings.Join(shell, " "), "--timeout=" + buildTimeout(h)}
	cmd := exec.CommandContext(ctx, "rsync", append(flags, args...)...)
	return cmd.Run()
}

func sendBuild(ctx context.Context, h *config.BuildHost, dir string, q BuildRequest) bool {
	// Compare bytes also when an edit preserves size and modification time.
	if buildCopy(ctx, h, "-a", "--delete", "--checksum", filepath.Join(dir, "tree")+"/", h.SSH+":jobs/"+q.Job+"/in/") != nil {
		return false
	}
	// Shared caches are additive. Only the package managers' downloaded
	// dependencies travel, never VCS checkouts or the rest of Cargo's home.
	syncCache := func(path, tool string, extra ...string) bool {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		return err == nil && info.IsDir() && filepath.IsAbs(path) &&
			buildCopy(ctx, h, append(extra, "-a", path+"/", h.SSH+":modules/"+tool+"/")...) == nil
	}
	if q.Args[0] != "cargo" {
		b, err := ExecStdout(ctx, []string{"GOTOOLCHAIN=local"}, "go", "env", "GOMODCACHE")
		if err != nil || !syncCache(strings.TrimSuffix(string(b), "\n"), "go", "--exclude=/cache/vcs") {
			return false
		}
	}
	if q.Args[0] != "go" {
		home := os.Getenv("CARGO_HOME")
		if home == "" {
			user, err := os.UserHomeDir()
			if err != nil {
				return false
			}
			home = filepath.Join(user, ".cargo")
		}
		if !syncCache(filepath.Join(home, "registry"), "cargo") {
			return false
		}
	}
	return true
}

// Download to an empty folder, never into the worktree. Only an exit
// confirmed by this job's result file authorizes installing its outputs.
func receiveBuild(ctx context.Context, h *config.BuildHost, dir string, q BuildRequest, exit int) bool {
	dest := filepath.Join(dir, "returned")
	if buildCopy(ctx, h, "-rtp", "--include=/result.json", "--include=/out/***", "--exclude=*", h.SSH+":jobs/"+q.Job+"/", dest+"/") != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dest, "result.json"))
	// This single-field record has one wire representation apart from
	// whitespace. Reject duplicate or unexpected fields, including null.
	var result bytes.Buffer
	want, errJSON := json.Marshal(BuildResult{Exit: exit})
	if err != nil || errJSON != nil || json.Compact(&result, data) != nil || !bytes.Equal(result.Bytes(), want) {
		return false
	}
	return returnFiles(filepath.Join(dest, "out"), ".", q.Out) == nil
}
