package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/runner"
)

func buildCommand(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("coordinator build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "config/runner.json", "the runner's configuration file")
	local := fs.Bool("local", false, "run here even with a build host")
	var out []string
	fs.Func("out", "file to bring back, relative to the worktree (repeatable)", func(path string) error {
		out = append(out, path)
		return nil
	})
	if err := fs.Parse(argv); err != nil {
		return 1, err
	}
	if fs.NArg() == 0 {
		return 1, fmt.Errorf("usage: coordinator build -config file [--out path] [--local] -- command [args...]")
	}
	cfg, err := config.LoadRunner(*file)
	if err != nil {
		return 1, err
	}
	return runner.Build(ctx, cfg, fs.Args(), out, *local, stdout, stderr)
}
