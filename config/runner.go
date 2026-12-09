package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Runner is the runner's own file (DESIGN §9): it runs as the owner on its machine, apart from the
// service, and reads only this. Paths may start with "~/" (the owner's home).
type Runner struct {
	// The coordinator, and the file with the runner agent's token (never printed).
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
	// Where worktrees go, the runner's state, and each repository's checkout on the runner's machine.
	Worktrees string            `json:"worktrees"`
	StateDir  string            `json:"state_dir"`
	Checkouts map[string]string `json:"checkouts"`
	Interval  Duration          `json:"interval"` // default 15s
	// The workers' GitHub token (push and pull requests only).
	GitHubTokenFile string `json:"github_token_file"`
	Claude          *struct {
		Command      string   `json:"command"`        // claude
		Tmux         string   `json:"tmux"`           // tmux
		TmuxSocket   string   `json:"tmux_socket"`    // the workers' tmux server (-L); empty: the default one
		MCPTokenFile string   `json:"mcp_token_file"` // the Claude worker agent's MCP token
		EndGrace     Duration `json:"end_grace"`      // after /exit, killed (default 60s)
		// ReviewDirs: folders a Claude reviewer may read besides its worktree (--add-dir), e.g.
		// where the RULES files are.
		ReviewDirs []string `json:"review_dirs"`
	} `json:"claude"`
	Codex *struct {
		Socket       string `json:"socket"`         // the app-server daemon's socket
		MCPTokenFile string `json:"mcp_token_file"` // the Codex worker agent's MCP token
	} `json:"codex"`
	// Proposer drafts the splits of size L issues with Claude Code as a text-only call,
	// as a Unix user of its own (it never runs as the owner); absent, none.
	Proposer *struct {
		Command string   `json:"command"` // the drafter's claude, an absolute path (sudo's rule names it)
		User    string   `json:"user"`    // the drafter's Unix user (sudo -n -u <user>), required
		Model   string   `json:"model"`   // e.g. sonnet; empty: Claude Code's default
		Timeout Duration `json:"timeout"` // default 5m
	} `json:"proposer"`
	// BuildHost is the optional machine that builds and tests for the sessions (DESIGN, "Build
	// host"); absent, the feature is off. Defaults are filled in when the file is loaded.
	BuildHost *BuildHost `json:"build_host"`
	// PushCheck is what a worker's push to a public repository is checked for; absent, the
	// defaults.
	PushCheck PushCheck `json:"push_check"`
}

// PushCheck is the check of a push to a public repository (a zero field takes its default).
type PushCheck struct {
	MaxFileBytes int64    `json:"max_file_bytes"` // default 5 MiB
	BuildOutput  []string `json:"build_output"`   // name patterns; "name/" folders only
	DenyListFile string   `json:"deny_list_file"` // empty: the one git's leakscan.denyList names
}

// BuildHost describes the build host the runner connects to over SSH.
type BuildHost struct {
	SSH               string   `json:"ssh"`  // user@host, without a port
	Port              *int     `json:"port"` // 1 to 65535, default 22
	AgentIdentityFile string   `json:"agent_identity_file"`
	CopyIdentityFile  string   `json:"copy_identity_file"`
	KnownHostsFile    string   `json:"known_hosts_file"` // the host's key, filed under its address and port
	ConnectTimeout    Duration `json:"connect_timeout"`  // default 5s
	MaxDuration       Duration `json:"max_duration"`     // default 15m
}

const (
	defaultBuildHostPort           = 22
	defaultBuildHostConnectTimeout = 5 * time.Second
	defaultBuildHostMaxDuration    = 15 * time.Minute
)

// checkBuildHost expands the section's paths, fills its defaults and returns what is wrong with it.
func checkBuildHost(b *BuildHost, expand func(*string)) []error {
	var errs []error
	if err := sshTarget(b.SSH); err != nil {
		errs = append(errs, fmt.Errorf("build_host.ssh %q: %w", b.SSH, err))
	}
	if b.Port == nil {
		port := defaultBuildHostPort
		b.Port = &port
	} else if *b.Port < 1 || *b.Port > 65535 {
		errs = append(errs, fmt.Errorf("build_host.port %d: a whole number from 1 to 65535", *b.Port))
	}
	for name, p := range map[string]*string{
		"agent_identity_file": &b.AgentIdentityFile, "copy_identity_file": &b.CopyIdentityFile, "known_hosts_file": &b.KnownHostsFile,
	} {
		expand(p)
		if !filepath.IsAbs(*p) {
			errs = append(errs, fmt.Errorf("build_host.%s %q: required, an absolute path or starting with ~/", name, *p))
		}
	}
	for name, d := range map[string]*Duration{"connect_timeout": &b.ConnectTimeout, "max_duration": &b.MaxDuration} {
		if d.Duration < 0 {
			errs = append(errs, fmt.Errorf("build_host.%s must not be negative", name))
		}
	}
	if b.ConnectTimeout.Duration == 0 {
		b.ConnectTimeout.Duration = defaultBuildHostConnectTimeout
	}
	if b.MaxDuration.Duration == 0 {
		b.MaxDuration.Duration = defaultBuildHostMaxDuration
	}
	return errs
}

// refuseBuildHostNull refuses an explicit null for build_host or its port: decoding into a pointer
// turns null into "absent", which would silently switch the feature off or pick the default port.
func refuseBuildHostNull(raw []byte) error {
	var top struct {
		BuildHost json.RawMessage `json:"build_host"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return err
	}
	if string(top.BuildHost) == "null" {
		return errors.New("build_host must not be null: leave the section out to turn the feature off")
	}
	var section struct {
		Port json.RawMessage `json:"port"`
	}
	if top.BuildHost != nil {
		if err := json.Unmarshal(top.BuildHost, &section); err != nil {
			return err
		}
	}
	if string(section.Port) == "null" {
		return errors.New("build_host.port must not be null: a whole number from 1 to 65535, or leave it out for 22")
	}
	return nil
}

// sshTarget checks "user@host": both parts present, no port (that is its own option), no
// whitespace, and neither part starting with "-" so that ssh never reads it as an option.
func sshTarget(s string) error {
	user, host, ok := strings.Cut(s, "@")
	if !ok || user == "" || host == "" || strings.Contains(host, "@") {
		return errors.New("required, written user@host")
	}
	if strings.ContainsAny(s, " \t\r\n:") {
		return errors.New("no spaces, and no port (use build_host.port)")
	}
	if strings.HasPrefix(user, "-") || strings.HasPrefix(host, "-") {
		return errors.New("must not start with \"-\"")
	}
	return nil
}

// LoadRunner reads and checks the runner's file, with "~/" expanded.
func LoadRunner(path string) (Runner, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Runner{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Runner
	if err := dec.Decode(&r); err != nil {
		return Runner{}, fmt.Errorf("runner config %s: %w", path, err)
	}
	if err := refuseBuildHostNull(raw); err != nil {
		return Runner{}, fmt.Errorf("runner config %s: %w", path, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Runner{}, err
	}
	expand := func(p *string) {
		if rest, ok := strings.CutPrefix(*p, "~/"); ok {
			*p = filepath.Join(home, rest)
		}
	}
	for _, p := range []*string{&r.TokenFile, &r.Worktrees, &r.StateDir, &r.GitHubTokenFile} {
		expand(p)
	}
	for k, v := range r.Checkouts {
		expand(&v)
		r.Checkouts[k] = v
	}
	if r.Claude != nil {
		expand(&r.Claude.MCPTokenFile)
		for i := range r.Claude.ReviewDirs {
			expand(&r.Claude.ReviewDirs[i])
		}
	}
	if r.Codex != nil {
		expand(&r.Codex.Socket)
		expand(&r.Codex.MCPTokenFile)
	}
	var errs []error
	if r.PushCheck.MaxFileBytes < 0 {
		errs = append(errs, errors.New("push_check.max_file_bytes must not be negative"))
	}
	for _, p := range r.PushCheck.BuildOutput {
		name := strings.TrimSuffix(p, "/")
		if _, err := filepath.Match(name, ""); err != nil || name == "" || strings.Contains(name, "/") {
			errs = append(errs, fmt.Errorf("push_check.build_output %q: a pattern for one file or folder name", p))
		}
	}
	if f := &r.PushCheck.DenyListFile; *f != "" {
		expand(f)
		if !filepath.IsAbs(*f) {
			errs = append(errs, fmt.Errorf("push_check.deny_list_file %q: an absolute path or starting with ~/", *f))
		}
	}
	if r.BuildHost != nil {
		errs = append(errs, checkBuildHost(r.BuildHost, expand)...)
	}
	need := func(ok bool, what string) {
		if !ok {
			errs = append(errs, errors.New(what+" is required"))
		}
	}
	need(strings.HasPrefix(r.URL, "http://127.0.0.1:") || strings.HasPrefix(r.URL, "http://localhost:"), "url (the coordinator on this machine)")
	need(r.TokenFile != "" && r.Worktrees != "" && r.StateDir != "" && r.GitHubTokenFile != "", "token_file, worktrees, state_dir and github_token_file")
	need(len(r.Checkouts) > 0, "checkouts")
	for _, p := range append([]string{r.TokenFile, r.Worktrees, r.StateDir, r.GitHubTokenFile}, values(r.Checkouts)...) {
		if !filepath.IsAbs(p) {
			errs = append(errs, fmt.Errorf("%q: paths must be absolute or start with ~/", p))
		}
	}
	if c := r.Claude; c != nil {
		need(c.Command != "" && c.Tmux != "" && c.MCPTokenFile != "", "claude.command, claude.tmux and claude.mcp_token_file")
	}
	if p := r.Proposer; p != nil {
		need(p.Command != "", "proposer.command")
		need(drafterUser(p.User) == nil, "proposer.user (the drafter's own Unix user, never the owner's or root)")
		need(filepath.IsAbs(p.Command), "proposer.command (an absolute path: the sudo rule allows exactly it)")
	}
	if c := r.Codex; c != nil {
		need(filepath.IsAbs(c.Socket) && filepath.IsAbs(c.MCPTokenFile), "codex.socket and codex.mcp_token_file (absolute or ~/)")
	}
	if r.Interval.Duration < 0 || (r.Claude != nil && r.Claude.EndGrace.Duration < 0) || (r.Proposer != nil && r.Proposer.Timeout.Duration < 0) {
		errs = append(errs, errors.New("durations must not be negative"))
	}
	if errs != nil {
		return Runner{}, fmt.Errorf("runner config %s: %w", path, errors.Join(errs...))
	}
	return r, nil
}

func values(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// drafterUser checks the split drafter's Unix user: an existing user by name, neither root
// nor the user the runner runs as (the owner), whatever name or number points at them.
func drafterUser(name string) error {
	if name == "" || strings.HasPrefix(name, "#") {
		return errors.New("a user name")
	}
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	if u.Uid == "0" || u.Uid == strconv.Itoa(os.Getuid()) {
		return errors.New("not root, not the owner")
	}
	return nil
}
