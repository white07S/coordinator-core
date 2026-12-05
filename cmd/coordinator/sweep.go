package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/dupl"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/refactor"
	"github.com/white07S/coordinator-core/internal/runner"
)

// refactorSweep is the weekly refactor sweep, run on the runner's machine (it needs the checkouts and Go):
// for each repository the coordinator writes with a checkout in the runner's file, it reads
// origin's main in a fresh detached worktree, finds near-duplicates (dupl, the rule of three) and
// oversized functions, and files each new finding as an issue through intake, in Backlog, as the
// lead's agent, within the weekly cap. dry ("dry-run") prints the findings and files nothing.
func refactorSweep(ctx context.Context, path, runnerPath, dry string) error {
	if dry != "" && dry != "dry-run" {
		return fmt.Errorf("refactor-sweep: the word after it is dry-run, or nothing; got %q", dry)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	sw := cfg.Coordinator.RefactorSweep
	if !sw.Enabled && dry == "" {
		return errors.New("refactor-sweep: off (coordinator.refactor_sweep.enabled); `coordinator refactor-sweep dry-run` shows what it would file")
	}
	rc, err := config.LoadRunner(runnerPath)
	if err != nil {
		return err
	}
	var in *intake.Service
	s, err := deploymentStoreOf(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	gh := cfg.Tracker.GitHub
	if in, err = intake.New(s, gh.Repositories, gh.Board); err != nil {
		return err
	}
	in.Wait = 0 // the server's outbox creates the issues
	if d := cfg.Coordinator.Intake.Duplicates; d != (intake.Duplicates{}) {
		in.Duplicates = d // the deployment's thresholds, as the server's intake has them
	}
	// One sweep at a time on this machine: the weekly cap is checked and spent across several
	// transactions.
	unlock, err := sweepLock()
	if err != nil {
		return err
	}
	defer unlock()
	perWeek := sw.PerWeek
	if perWeek <= 0 {
		perWeek = 3
	}
	var errs []error
	for repo := range gh.RepoWorkers() { // the repositories it writes
		checkout, ok := rc.Checkouts[repo]
		if !ok {
			fmt.Printf("%s: no checkout on this machine; skipped\n", repo)
			continue
		}
		findings, err := sweepOne(ctx, checkout, refactor.Options{MaxLines: sw.MaxLines})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo, err))
			continue
		}
		if dry != "" {
			for _, f := range findings {
				fmt.Printf("%s: %s %s\n", repo, refactor.Task(repo, f).Title, f.Fingerprint())
			}
			continue
		}
		filed, err := refactor.File(ctx, s, in, "claude", repo, findings, perWeek)
		for _, t := range filed {
			fmt.Printf("%s: filed %q\n", repo, t)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

// sweepOne finds the findings of origin's main of the checkout, in a detached worktree of its
// own (the checkout and agents' worktrees are left alone), removed after.
func sweepOne(ctx context.Context, checkout string, o refactor.Options) ([]refactor.Finding, error) {
	git := func(args ...string) ([]byte, error) {
		return runner.Exec(ctx, nil, "git", append([]string{"-C", checkout}, args...)...)
	}
	if _, err := git("fetch", "-q", "origin"); err != nil {
		return nil, err
	}
	// origin/HEAD as GitHub says it now (a checkout may lack it, or hold a stale one).
	if _, err := git("remote", "set-head", "origin", "--auto"); err != nil {
		return nil, err
	}
	base, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "refactor-sweep-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if _, err := git("worktree", "add", "-q", "--detach", dir, strings.TrimSpace(string(base))); err != nil {
		return nil, err
	}
	defer func() { _, _ = git("worktree", "remove", "--force", dir) }()
	plumbing, err := dupl.Run(ctx, dir, o.Threshold)
	if err != nil {
		return nil, err
	}
	return refactor.Find(dir, plumbing, o)
}

// sweepLock takes the machine's sweep lock (a file lock in the user's cache), or says another
// sweep runs.
func sweepLock() (func(), error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "coordinator-refactor-sweep.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("refactor-sweep: another sweep is running on this machine")
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
