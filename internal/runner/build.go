package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/white07S/coordinator-core/config"
)

// Build runs a session's command in the current worktree. Only the remote
// attempt has a deadline. An ordinary remote test failure is a result.
func Build(ctx context.Context, cfg config.Runner, args, out []string, local bool, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("build: a command is required")
	}
	q := BuildRequest{Op: BuildRun, Args: args, Out: out}
	root, reason := "", ""
	var err error
	// remote is the whole remote attempt, with its time limit. Job stays empty, which is
	// unsupported, unless the host can take the command.
	remote := ctx
	if !local && cfg.BuildHost != nil && toolchainCommands[args[0]] != nil {
		var cancel context.CancelFunc
		remote, cancel = context.WithTimeout(ctx, cfg.BuildHost.MaxDuration.Duration)
		defer cancel()
		if root, q.Dir, err = worktreeFolder(remote); err == nil {
			q.Job = filepath.Base(root)
		}
		if errors.Is(remote.Err(), context.DeadlineExceeded) {
			return buildTimedOut(stderr)
		}
	}
	switch {
	case local:
		reason = "asked"
	case cfg.BuildHost == nil:
		reason = "off"
	case !jobName.MatchString(q.Job):
		reason = "unsupported command"
	default:
		if err := q.check(); err != nil {
			return 1, errors.New("build: --out requires a relative file inside the worktree outside private folders")
		}
		if !utf8.ValidString(strings.Join(args, "\n")) || !utf8.ValidString(strings.Join(out, "\n")) || !utf8.ValidString(q.Dir) {
			reason = "unsupported command"
			break
		}
		code, why := remoteBuild(remote, cfg, root, q, stdout, stderr)
		if errors.Is(remote.Err(), context.DeadlineExceeded) {
			return buildTimedOut(stderr)
		}
		if why == "" {
			return code, nil
		}
		reason = why
	}
	if ctx.Err() != nil {
		return 1, ctx.Err()
	}
	fmt.Fprintf(stderr, "build: locally (%s)\n", reason)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func buildTimedOut(stderr io.Writer) (int, error) {
	fmt.Fprintln(stderr, "build: remote attempt exceeded max_duration")
	return 124, nil
}

func buildJobDir(stateDir, name string) string {
	return filepath.Join(stateDir, "builds", name)
}

// worktreeFolder returns the root of the Git worktree around the working directory, and the
// working directory relative to it: "" at the root.
func worktreeFolder(ctx context.Context) (root, dir string, err error) {
	ask := func(what string) string {
		out, e := ExecStdout(ctx, nil, "git", "rev-parse", what)
		err = errors.Join(err, e)
		return strings.TrimSuffix(string(out), "\n")
	}
	root, dir = ask("--show-toplevel"), strings.TrimSuffix(ask("--show-prefix"), "/")
	return root, dir, err
}

// remoteBuild returns either a confirmed exit code or a reason to run locally.
func remoteBuild(ctx context.Context, cfg config.Runner, root string, q BuildRequest, stdout, stderr io.Writer) (int, string) {
	state := cfg.StateDir
	if !filepath.IsAbs(state) {
		state = filepath.Join(root, state)
	}
	job := buildJobDir(state, q.Job)
	if os.MkdirAll(job, 0o700) != nil {
		return 0, "secret: a file name"
	}
	// Keep the job reserved through the return copy. The agent releases
	// its lock as soon as it reports the exit code.
	unlock, ok, err := TryLock(filepath.Join(job, "lock"))
	if err != nil || !ok {
		return 0, "busy"
	}
	defer unlock()
	// With the lock held, any previous attempt belonged to a client that died.
	const attemptPrefix = "attempt-"
	if removePrefixedTrees(job, attemptPrefix) != nil {
		return 0, "secret: a file name"
	}
	dir, err := os.MkdirTemp(job, attemptPrefix)
	if err != nil {
		return 0, "secret: a file name"
	}
	defer removeTree(dir)
	cache := filepath.Join(job, "hashes")
	if why := stageBuild(ctx, root, dir, cache, q); why != "" {
		return 0, why
	}

	return runOnHost(ctx, cfg.BuildHost, root, q, dir, cache, stdout, stderr)
}

func buildAgentCommand(ctx context.Context, host *config.BuildHost) *exec.Cmd {
	return exec.CommandContext(ctx, "ssh", append(buildSSH(host, host.AgentIdentityFile), host.SSH)...)
}

// removeBuildJob runs after the worktree is gone. A client may still be
// returning files. Leave it alone and let the next cleanup try again.
func (r *Runner) removeBuildJob(ctx context.Context, name string) error {
	if r.BuildHost == nil || !jobName.MatchString(name) {
		return nil
	}
	job := buildJobDir(r.StateDir, name)
	unlock, ok, err := TryLock(filepath.Join(job, "lock"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Cleanup may have stopped between the local and remote removals.
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("build job %s is still running", name)
	default:
		defer unlock()
		if err := removeTree(job); err != nil {
			return err
		}
	}

	// An unavailable host must not hold up the runner. The host expires
	// idle jobs, so make just one short attempt.
	ctx, cancel := context.WithTimeout(ctx, min(10*time.Second, r.BuildHost.ConnectTimeout.Duration))
	defer cancel()
	ssh := buildAgentCommand(ctx, r.BuildHost)
	ssh.WaitDelay = time.Second
	var request bytes.Buffer
	if err := json.NewEncoder(&request).Encode(BuildRequest{Op: BuildRemove, Job: name}); err != nil {
		return err
	}
	ssh.Stdin = &request
	out, err := ssh.Output()
	var reply BuildMessage
	if err == nil {
		err = json.Unmarshal(out, &reply)
	}
	if err != nil || reply.Type != "removed" {
		r.log().Warn("runner: build host did not confirm job removal", "job", name, "reply", reply.Type, "err", err)
	}
	return nil
}

func runOnHost(ctx context.Context, host *config.BuildHost, root string, q BuildRequest, dir, cache string, stdout, stderr io.Writer) (int, string) {
	ssh := buildAgentCommand(ctx, host)
	in, err := ssh.StdinPipe()
	if err != nil {
		return 0, "absent"
	}
	output, err := ssh.StdoutPipe()
	if err != nil || ssh.Start() != nil {
		in.Close()
		return 0, "absent"
	}
	defer func() {
		in.Close()
		ssh.Wait()
	}()
	send, recv := json.NewEncoder(in), json.NewDecoder(output)
	recv.DisallowUnknownFields()
	var reply BuildMessage
	if send.Encode(q) != nil || recv.Decode(&reply) != nil {
		return 0, "absent"
	}
	switch reply.Type {
	case "busy", "full":
		return 0, reply.Type
	case "ready":
	default:
		// An agent of an earlier version refuses the field it does not know.
		if q.Dir != "" && reply.Type == "error" && strings.HasSuffix(reply.Error, `unknown field "dir"`) {
			return 0, "version"
		}
		return 0, "absent"
	}
	if !sendBuild(ctx, host, dir, q) {
		return 0, "absent"
	}
	// The next command may skip only bytes actually copied. A lost
	// cache update simply costs another scan.
	_ = os.Rename(filepath.Join(dir, "hashes"), cache)
	if send.Encode(BuildStep{Step: "toolchain"}) != nil {
		return 0, "lost"
	}
	var report BuildMessage
	if recv.Decode(&report) != nil {
		return 0, "lost"
	}
	if report.Type == "folder" {
		return 0, "folder"
	}
	local, err := Toolchain(q.Args[0], func(args []string) (string, error) {
		b, err := ExecStdout(ctx, nil, args[0], args[1:]...)
		return string(b), err
	})
	if err != nil || report.Type != "toolchain" || !maps.Equal(local, report.Toolchain) {
		fmt.Fprintf(stderr, "build: toolchain local %q (%v), host %q (%s)\n", local, err, report.Toolchain, report.Error)
		return 0, "toolchain"
	}
	if send.Encode(BuildStep{Step: "run"}) != nil {
		return 0, "lost"
	}
	fmt.Fprintln(stderr, "build: on the build host")
	exit, ok := buildExit(recv, stdout, stderr)
	if !ok || !receiveBuild(ctx, host, root, dir, q, exit) {
		return 0, "lost"
	}
	return exit, ""
}

// buildExit forwards output as it arrives. EOF without an exit is a lost job.
func buildExit(recv *json.Decoder, stdout, stderr io.Writer) (int, bool) {
	for {
		var m BuildMessage
		if recv.Decode(&m) != nil {
			return 0, false
		}
		switch m.Type {
		case "output":
			switch m.Stream {
			case "stdout":
				stdout.Write(m.Data)
			case "stderr":
				stderr.Write(m.Data)
			default:
				return 0, false
			}
		case "exit":
			if m.Exit == nil || *m.Exit < 0 || *m.Exit > 255 {
				return 0, false
			}
			return *m.Exit, true
		default:
			return 0, false
		}
	}
}
