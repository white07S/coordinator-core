package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/white07S/coordinator-core/internal/runner"
)

// buildAgent is `coordinator build-agent`, the build host's side of one command (DESIGN, "Build
// host"): it serves one client on in and out. It takes no configuration file; a forced command
// in the host account's authorized_keys gives it these flags.
func buildAgent(ctx context.Context, argv []string, in io.Reader, out io.Writer) error {
	a, err := parseBuildAgent(argv)
	if err != nil {
		return err
	}
	if a.Home, err = os.UserHomeDir(); err != nil {
		return err
	}
	return a.Serve(ctx, in, out)
}

func parseBuildAgent(argv []string) (runner.BuildAgent, error) {
	fs := flag.NewFlagSet("coordinator build-agent", flag.ContinueOnError) // errors go to stderr, never the protocol
	root := fs.String("root", "coordinator-builds", "the folder the agent keeps jobs and copied dependencies in")
	slots := fs.Int("slots", 2, "jobs that run at once")
	maxDisk := fs.Int64("max-disk-gb", 100, "disk the root may use (GiB) before a job starts")
	keep := fs.Duration("keep", 72*time.Hour, "folders of a job unused this long are removed")
	if err := fs.Parse(argv); err != nil {
		return runner.BuildAgent{}, err
	}
	switch {
	case fs.NArg() > 0:
		return runner.BuildAgent{}, fmt.Errorf("build-agent takes flags only; got %q", fs.Args())
	case *root == "":
		return runner.BuildAgent{}, errors.New("build-agent: -root is empty")
	case *slots < 1:
		return runner.BuildAgent{}, errors.New("build-agent: -slots must be at least 1")
	case *maxDisk < 1 || *maxDisk > 1<<30:
		return runner.BuildAgent{}, errors.New("build-agent: -max-disk-gb must be at least 1")
	case *keep <= 0:
		return runner.BuildAgent{}, errors.New("build-agent: -keep must be positive")
	}
	return runner.BuildAgent{Root: *root, Slots: *slots, MaxBytes: *maxDisk << 30, Keep: *keep}, nil
}
