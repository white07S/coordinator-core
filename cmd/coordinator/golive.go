package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strings"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/golive"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// The go-live kit's commands, each with flags of its own:
//
//	coordinator go-live check|on [flags]   the preconditions; `on` also runs the token trial and throws the switch
//	coordinator dispatcher off|hold|status [-reason r]
//
// The rulesets and the worker's access are managed outside the coordinator.
var kitCommands = map[string]bool{"go-live": true, "dispatcher": true}

func kitMain(ctx context.Context, command string, argv []string, out io.Writer) error {
	if len(argv) == 0 {
		return fmt.Errorf("usage: coordinator %s <verb> [flags]", command)
	}
	verb := argv[0]
	fs := flag.NewFlagSet(command+" "+verb, flag.ContinueOnError)
	cfgPath := fs.String("config", "/etc/coordinator/coordinator.json", "the deployed configuration (read with sudo when it is not readable)")
	envFile := fs.String("env-file", "/etc/coordinator/env", "the service's settings: the database and notifier addresses are read from it with sudo, over the environment (empty: the environment's, for a test coordinator)")
	runnerPath := fs.String("runner-config", "config/runner.json", "the runner's configuration")
	serviceURL := fs.String("service-url", "http://127.0.0.1:8536", "the coordinator's address")
	unit := fs.String("unit", "coordinator", "the service's systemd unit (empty: not checked)")
	runnerUnit := fs.String("runner-unit", "coordinator-runner", "the runner's user unit (empty: not checked)")
	issueWrites := fs.String("issue-writes", "refuse", "refuse: a worker's label or issue comment fails the trial; warn: reported only")
	rehearsal := fs.Bool("rehearsal", false, "against a test coordinator only (-unit \"\"): the owner's account checks and the ruleset's tries warn instead of refusing")
	reason := fs.String("reason", "", "why (kept with the switch)")
	trialIn := fs.String("trial-in", "", "on: the written repositories to run the worker-token trial in, comma-separated (default: the written ones that are not public)")
	if err := fs.Parse(argv[1:]); err != nil {
		return err
	}
	if *issueWrites != "refuse" && *issueWrites != "warn" {
		return errors.New("-issue-writes is refuse or warn")
	}
	if *rehearsal && (*unit != "" || *envFile != "") {
		return errors.New("-rehearsal is for a test coordinator only: give -unit \"\" -env-file \"\" and its own -config")
	}
	cfg, err := loadDeployed(ctx, *cfgPath)
	if err != nil {
		return err
	}
	names := []string{cfg.Store.Postgres.URLEnv}
	if a := cfg.Notifier.Alertmanager; a != nil && command == "go-live" {
		names = append(names, a.URLEnv)
	}
	if *envFile != "" {
		if err := golive.LoadEnvFile(ctx, *envFile, names...); err != nil {
			return err
		}
	}
	by := "owner"
	if u, err := user.Current(); err == nil {
		by = u.Username
	}

	s, err := deploymentStoreOf(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	// The database is the configuration's deployment's, or nothing is changed.
	if err := s.ClaimDeployment(ctx); err != nil {
		return err
	}
	if command == "dispatcher" {
		switch verb {
		case "off":
			if err := switches.Set(ctx, s, switches.Dispatcher, false, by, *reason); err != nil {
				return err
			}
			fmt.Fprintln(out, "dispatcher OFF: no new worker sessions from the next round (within 30 s); reviews and running sessions go on and are watched.")
			return dispatcherStatus(ctx, s, cfg.Coordinator.Dispatcher.Enabled, out)
		case "hold":
			if err := switches.Set(ctx, s, switches.DeployHold, true, by, *reason); err != nil {
				return err
			}
			fmt.Fprintln(out, "deploy HOLD: no new session of any kind is handed to the runner, reviews included; running sessions go on and are watched. `go-live on` lifts it.")
			return dispatcherStatus(ctx, s, cfg.Coordinator.Dispatcher.Enabled, out)
		case "status":
			return dispatcherStatus(ctx, s, cfg.Coordinator.Dispatcher.Enabled, out)
		}
		return errors.New("usage: coordinator dispatcher off|hold|status [-reason r] (on is `go-live on`)")
	}

	// go-live
	rc, err := config.LoadRunner(*runnerPath)
	if err != nil {
		return err
	}
	kit := &golive.Kit{Config: cfg, Runner: rc, ServiceURL: *serviceURL, Unit: *unit, RunnerUnit: *runnerUnit,
		IssueWrites: *issueWrites, Rehearsal: *rehearsal, GH: golive.RunGH, Git: golive.RunGit, Out: out}
	ok := kit.Report(kit.Check(ctx, s))
	if verb == "check" {
		if !ok {
			return errors.New("go-live: not ready (FAIL above)")
		}
		fmt.Fprintln(out, "go-live: ready")
		return nil
	}
	if verb != "on" {
		return errors.New("usage: coordinator go-live check|on [flags]")
	}
	if !ok {
		return errors.New("go-live: refused: a check failed (FAIL above); nothing was changed")
	}
	var named []string
	for _, r := range strings.Split(*trialIn, ",") {
		if r = strings.TrimSpace(r); r != "" {
			named = append(named, r)
		}
	}
	trials, err := golive.TrialRepos(cfg, named)
	if err != nil {
		return fmt.Errorf("go-live: refused: %w; the dispatcher stays off", err)
	}
	for _, repo := range golive.WrittenRepos(cfg) {
		if !slices.Contains(trials, repo) {
			fmt.Fprintf(out, "no token trial in %s (public, or not named): its access and rulesets are checked above\n", repo)
		}
	}
	for _, repo := range trials { // each: one protected repository proves nothing of another; only where the coordinator writes
		fmt.Fprintf(out, "token trial in %s:\n", repo)
		steps, err := kit.Trial(ctx, repo)
		passed := kit.ReportTrial(steps)
		if err != nil {
			return fmt.Errorf("go-live: refused: the token trial in %s: %w; the dispatcher stays off", repo, err)
		}
		if !passed {
			return fmt.Errorf("go-live: refused: in %s the worker's token can do more, or less, than it should (FAIL above); the dispatcher stays off", repo)
		}
	}
	if *reason == "" {
		*reason = "go-live: all checks and the token trial passed"
	}
	if err := golive.SwitchOn(ctx, s, by, *reason); err != nil {
		return err
	}
	fmt.Fprintf(out, "deploy hold lifted. dispatcher ON (by %s): new worker sessions start from the next round, one per provider at most.\n"+
		"Stop new worker sessions at once (reviews go on): coordinator dispatcher off\n", by)
	return nil
}

// dispatcherStatus prints the owner's switch, the deploy hold and what a drain waits for.
func dispatcherStatus(ctx context.Context, s *store.Store, enabled bool, out io.Writer) error {
	st, err := switches.Get(ctx, s, switches.Dispatcher)
	if err != nil {
		return err
	}
	hold, err := switches.Get(ctx, s, switches.DeployHold)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "switch: on=%v (by %q at %s: %q); configuration allows it: %v\n", st.On, st.By, st.At, st.Reason, enabled)
	if hold.On {
		fmt.Fprintf(out, "deploy hold: on (by %q at %s: %q)\n", hold.By, hold.At, hold.Reason)
	} else {
		fmt.Fprintln(out, "deploy hold: off")
	}
	running, starts, err := dispatch.Busy(ctx, s)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "sessions running: %d; starts at the runner, not yet reported: %d\n", running, starts)
	return nil
}

// loadDeployed reads the configuration; one readable by root only is copied with sudo first
// (it holds no secrets: it names where they are).
func loadDeployed(ctx context.Context, path string) (config.Config, error) {
	if f, err := os.Open(path); err == nil {
		f.Close()
		return config.Load(path)
	}
	tmp, err := os.CreateTemp("", "coordinator-config-*.json")
	if err != nil {
		return config.Config{}, err
	}
	defer os.Remove(tmp.Name())
	b, err := sudoCat(ctx, path)
	if err != nil {
		return config.Config{}, err
	}
	if _, err := tmp.Write(b); err != nil {
		return config.Config{}, err
	}
	tmp.Close()
	return config.Load(tmp.Name())
}

func sudoCat(ctx context.Context, path string) ([]byte, error) {
	b, err := execOutput(ctx, "sudo", "-n", "cat", path)
	if err != nil {
		return nil, fmt.Errorf("reading %s with sudo: %w", path, err)
	}
	return b, nil
}

func execOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}
