package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// Claude runs Claude Code workers in tmux, with remote control: an interactive
// session under the coordinator's session id (--session-id), named for the issue
// (--remote-control "<repo>#<n>", which the owner sees in the app), on the chosen model and
// effort, with the coordinator as its only MCP server (as the worker agent) and the worker's
// GitHub token as GH_TOKEN. The prompt is a file of the session's own (0600): tmux refuses a
// command over its message size (about 16 kB), so the pane's shell reads it (promptScript). A
// prompt over dispatch.MaxPrompt is near what Linux takes in one argument: the argument then only
// tells the session to read that file. tmux
// is given the command as arguments, and no value is ever part of a shell line; the tokens are in
// the session's own files, never on a command line, which other users of the machine can read.
//
// Alive while its tmux session is; the session's SessionEnd hook (a settings file of the
// runner's own) records why it ended. Busy or idle from `claude agents --json`, which also says
// busy for a session whose turn ended while a background command still runs: a worker's Stop
// hook marks that, and it is reported waiting. Stop sends
// /exit, and kills the tmux session after EndGrace.
type Claude struct {
	Command string // claude
	Tmux    string // tmux
	// Socket is the tmux server's name (`tmux -L <Socket>`): the workers' own server, apart from
	// the owner's (whose `kill-server` would end them, and whose environment they would get).
	// Empty: tmux's default server.
	Socket      string
	Self        string // this program, for the session's hooks: <Self> runner-hook <event> <StateDir>
	StateDir    string
	MCPURL      string                 // the coordinator's MCP endpoint
	MCPToken    func() (string, error) // the worker agent's MCP token
	GitHubToken func() (string, error) // the worker's GitHub token (push and PRs only)
	EndGrace    time.Duration
	Run         Run
	Home        string   // for the transcript's path (~/.claude/projects/...)
	ReviewDirs  []string // folders a reviewer may read besides its worktree (runner file's review_dirs)
	// TrustFile is Claude Code's ~/.claude.json: a session is not started in a repository it does
	// not trust (it would wait at the trust prompt). Empty: not checked.
	TrustFile string
	// StartWatch is how long a new pane is watched for a dialog; 0: not watched.
	StartWatch time.Duration
	Log        *slog.Logger
}

func (c *Claude) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// promptScript runs "$@" (after the prompt's file, $1) with the file's text as its last
// argument. It is fixed: the file and the command reach it as positional parameters, so nothing
// in them is read as shell syntax. exec leaves the tool as the pane's own process.
const promptScript = `prompt=$(cat -- "$1") || exit; shift; exec "$@" "$prompt"`

var tmuxName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// name is the tmux session's: coord-<worktree>-<the session id>. The whole id, so that a
// session the runner lost track of (a crash between starting it and saving its state) can be
// found again (Discover).
func (c *Claude) name(sessionID string, worktree string) string {
	return "coord-" + tmuxName.ReplaceAllString(worktree, "_") + "-" + sessionID
}

var coordSession = regexp.MustCompile(`^coord-.*-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

// tmux runs a tmux command on the workers' server.
func (c *Claude) tmux(ctx context.Context, args ...string) ([]byte, error) {
	if c.Socket != "" {
		args = append([]string{"-L", c.Socket}, args...)
	}
	return c.Run(ctx, nil, c.Tmux, args...)
}

// Discover lists the coord- tmux sessions, by session id: the runner adopts those it does not
// know, and the coordinator then keeps or stops them.
func (c *Claude) Discover(ctx context.Context) (map[string]Handle, error) {
	out, err := c.tmux(ctx, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		if tmuxGone(err) {
			return nil, nil // no tmux server: no sessions
		}
		return nil, err
	}
	found := map[string]Handle{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if m := coordSession.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			found[m[1]] = Handle{"tmux": m[0]}
		}
	}
	return found, nil
}

// tmuxGone says whether a tmux error means the session (or the whole server) is not there, as
// against a failure to ask (no binary, a socket problem): only then is a session gone.
func tmuxGone(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "can't find session") || strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "session not found") || strings.Contains(msg, "error connecting to")
}

// Start writes the session's settings (the hooks) and MCP configuration, and starts it.
func (c *Claude) Start(ctx context.Context, s Spec) (Handle, error) {
	dir := filepath.Join(c.StateDir, "sessions", s.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var secrets []string // redacted from errors
	hook := func(event string) string {
		return strings.Join([]string{shellQuote(c.Self), "runner-hook", event, shellQuote(c.StateDir)}, " ")
	}
	hooks := map[string]any{"SessionEnd": commandHook(hook("session-end"))}
	settings := map[string]any{"hooks": hooks}
	var mcp map[string]any
	if rv := s.Payload.Review; rv != nil {
		// A reviewer: no GitHub token, no memory of other work, and the review endpoint as
		// its only MCP server, with this review's own token.
		env, priv, err := reviewerEnv(s.Worktree, c.Home)
		if err != nil {
			return nil, err
		}
		// Claude Code's own temporary files (its scratchpad) would go to the system's.
		if err := claudeTmpDir(priv, env); err != nil {
			return nil, err
		}
		settings["env"], settings["autoMemoryEnabled"] = env, false
		// The owner's user settings are not loaded (reviewFlags): their answer to the bypass
		// question is given here, or the session would stop at it with nobody to answer.
		settings["skipDangerousModePermissionPrompt"] = true
		// It runs like a worker: no permission prompts and no
		// sandbox, so nothing it needs (its toolchains, the tests, its one tool) is refused. What
		// keeps it clean is unchanged: a new worktree, no memory, no GitHub token, one MCP tool.
		mcp = map[string]any{"mcpServers": map[string]any{"review": map[string]any{
			"type": "http", "url": rv.URL, "headers": map[string]string{"Authorization": "Bearer " + rv.Token}}}}
		secrets = append(secrets, rv.Token)
	} else {
		gh, err := c.GitHubToken()
		if err != nil {
			return nil, fmt.Errorf("the worker's GitHub token: %w", err)
		}
		token, err := c.MCPToken()
		if err != nil {
			return nil, fmt.Errorf("the worker's MCP token: %w", err)
		}
		env, priv, err := sessionEnv(gh, s)
		if err != nil {
			return nil, err
		}
		if err := claudeTmpDir(priv, env); err != nil {
			return nil, err
		}
		settings["env"] = env
		// A turn ends (Stop); one the session takes up again, by a prompt or a tool call, unmarks it.
		resumed := commandHook("rm -f " + shellQuote(c.waitingMark(s.SessionID)))
		hooks["Stop"], hooks["UserPromptSubmit"], hooks["PreToolUse"] = commandHook(hook("stop")), resumed, resumed
		if s.Payload.Public != nil {
			// Nothing of the tool in a public repository's commits and pull requests: no
			// co-author line, no generated-with line, no session link.
			settings["attribution"] = map[string]any{"commit": "", "pr": "", "sessionUrl": false}
		}
		mcp = map[string]any{"mcpServers": map[string]any{"coordinator": map[string]any{
			"type": "http", "url": c.MCPURL, "headers": map[string]string{"Authorization": "Bearer " + token}}}}
		secrets = append(secrets, gh, token)
	}
	if err := writeJSON(filepath.Join(dir, "settings.json"), settings); err != nil {
		return nil, err
	}
	if err := writeJSON(filepath.Join(dir, "mcp.json"), mcp); err != nil {
		return nil, err
	}
	name := c.name(s.SessionID, s.Payload.Worktree)
	h := Handle{"tmux": name, "transcript": c.transcript(s.Worktree, s.SessionID)}
	if _, err := c.tmux(ctx, "has-session", "-t", "="+name); err == nil {
		return h, nil // started before (a crash, or a lost report): adopted, never started twice
	}
	if c.TrustFile != "" {
		if err := ClaudeTrusts(c.TrustFile, s.Worktree); err != nil {
			return nil, err
		}
	}
	prompt := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(prompt, []byte(s.Payload.Prompt), 0o600); err != nil {
		return nil, err
	}
	first := prompt // the file whose text is the argument
	if len(s.Payload.Prompt) > dispatch.MaxPrompt {
		first = filepath.Join(dir, "first.txt")
		if err := os.WriteFile(first, []byte("Your instructions are too long for one message. They are in the file "+
			prompt+". Before anything else, read all of it to its end, in parts if need be, and follow it as your "+
			"first message.\n"+s.buildHint), 0o600); err != nil {
			return nil, err
		}
	}
	args := []string{"new-session", "-d", "-s", name, "-c", s.Worktree, "--",
		"/bin/sh", "-c", promptScript, "sh", first, c.Command, "--session-id", s.SessionID}
	if s.Payload.Review == nil {
		args = append(args, "--remote-control", s.Payload.Remote)
	}
	if s.Payload.Model != "" {
		args = append(args, "--model", s.Payload.Model)
	}
	if s.Payload.Effort != "" {
		args = append(args, "--effort", s.Payload.Effort)
	}
	if s.Payload.Review != nil {
		args = append(args, reviewFlags(c.ReviewDirs)...)
	} else {
		args = append(args, "--dangerously-skip-permissions")
	}
	args = append(args, "--settings", filepath.Join(dir, "settings.json"),
		"--strict-mcp-config", "--mcp-config", filepath.Join(dir, "mcp.json"),
		"--") // --mcp-config takes several values: without "--" it would take the prompt
	if _, err := c.tmux(ctx, args...); err != nil {
		return nil, redact(err, secrets...)
	}
	if err := c.watchStart(ctx, name, h["transcript"], secrets); err != nil {
		return nil, err
	}
	return h, nil
}

// reviewFlags make a Claude reviewer uncontaminated and unattended (reviewers
// run like workers): --setting-sources "" loads none of the owner's user
// settings and none of the pull request's own .claude settings (project, local), only the file
// --settings names (--restricted would too, but refuses skipped permissions); --tools leaves
// only these built-in tools; permissions are skipped, as for a worker, so nobody has to answer
// and nothing it needs is refused. dirs (the runner file's review_dirs) are added, for the
// RULES files.
func reviewFlags(dirs []string) []string {
	flags := []string{"--setting-sources", "", "--tools", "Read,Grep,Glob,Bash", "--dangerously-skip-permissions"}
	for _, d := range dirs {
		flags = append(flags, "--add-dir", d)
	}
	return flags
}

// claudeDir is the folder of Claude Code's temporary files in a session's private folder.
const claudeDir = "claude"

// claudeTmpDir keeps Claude Code's own temporary files (its scratchpad), which would go to the
// system's, in the session's private folder priv.
func claudeTmpDir(priv string, env map[string]string) error {
	env["CLAUDE_CODE_TMPDIR"] = filepath.Join(priv, claudeDir)
	return ownDir(env["CLAUDE_CODE_TMPDIR"])
}

// transcript is where Claude Code keeps the session's transcript: its project folder is the
// working directory with every character but letters, digits and '-' turned into '-'.
func (c *Claude) transcript(cwd, sessionID string) string {
	project := regexp.MustCompile(`[^A-Za-z0-9-]`).ReplaceAllString(cwd, "-")
	return filepath.Join(c.Home, ".claude", "projects", project, sessionID+".jsonl")
}

// Status: alive while its tmux session is; then why it ended, from the hook.
func (c *Claude) Status(ctx context.Context, sessionID string, h Handle) (State, error) {
	if _, err := c.tmux(ctx, "has-session", "-t", "="+h["tmux"]); err != nil {
		if !tmuxGone(err) {
			return State{}, err // could not ask: unknown this round, never "gone"
		}
		reason, _ := os.ReadFile(filepath.Join(c.StateDir, "ended", sessionID))
		return State{Alive: false, Reason: strings.TrimSpace(string(reason))}, nil
	}
	st := State{Alive: true}
	if at, err := time.Parse(time.RFC3339, h["stop_at"]); err == nil && time.Since(at) > c.endGrace() {
		// Asked to end and still there: kill it. Gone, the next status says so.
		_, err := c.tmux(ctx, "kill-session", "-t", "="+h["tmux"])
		return st, err
	}
	// A dialog on screen: the coordinator tells the owner, who answers it (never the runner).
	// Not for a session being ended: it is killed after the grace whatever its pane shows.
	if h["stop_at"] == "" {
		var read bool
		st.Dialog, read = c.dialog(ctx, h["tmux"])
		st.DialogUnknown = !read
	}
	out, err := c.Run(ctx, nil, c.Command, "agents", "--json")
	if err != nil {
		return st, nil // alive; the activity is not known this round
	}
	var agents []struct {
		SessionID string `json:"sessionId"`
		Status    string `json:"status"`
	}
	if json.Unmarshal(out, &agents) == nil {
		for _, a := range agents {
			if a.SessionID == sessionID && (a.Status == "busy" || a.Status == "idle") {
				st.Activity = a.Status
			}
		}
	}
	if st.Activity == "busy" {
		if _, err := os.Stat(c.waitingMark(sessionID)); err == nil {
			st.Activity = "waiting"
		}
	}
	return st, nil
}

// Stop asks the session to end (/exit); Status kills it after EndGrace.
func (c *Claude) Stop(ctx context.Context, _ string, h Handle) (Handle, error) {
	if h["stop_at"] != "" {
		return h, nil
	}
	// Never type into a dialog: Enter would pick its option (the owner's setting, say).
	// Held at one, or with a pane that cannot be read, the session is ended outright.
	if title, ok := c.dialog(ctx, h["tmux"]); title != "" || !ok {
		c.log().Warn("runner: ending a Claude session without /exit", "tmux", h["tmux"], "dialog", title, "pane_read", ok)
		if _, err := c.tmux(ctx, "kill-session", "-t", "="+h["tmux"]); err != nil && !tmuxGone(err) {
			return h, err
		}
		return h, nil
	}
	// "=<name>:" is the session's pane by its exact name ("=<name>" alone is a session target,
	// which send-keys does not take).
	if _, err := c.tmux(ctx, "send-keys", "-t", "="+h["tmux"]+":", "/exit", "Enter"); err != nil {
		if _, gone := c.tmux(ctx, "has-session", "-t", "="+h["tmux"]); gone != nil && tmuxGone(gone) {
			return h, nil // already gone
		}
		return h, err
	}
	out := Handle{}
	for k, v := range h {
		out[k] = v
	}
	out["stop_at"] = time.Now().UTC().Format(time.RFC3339)
	return out, nil
}

func (c *Claude) endGrace() time.Duration {
	if c.EndGrace > 0 {
		return c.EndGrace
	}
	return time.Minute
}

// commandHook is one command run at a hook event, in the settings file's form.
func commandHook(command string) []any {
	return []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command}}}}
}

// waitingMark is the file that says the session's last turn ended with background work left.
func (c *Claude) waitingMark(sessionID string) string {
	return filepath.Join(c.StateDir, "sessions", sessionID, "waiting") // removed with the session's files
}

// StopHook is a worker's Stop hook: Claude Code gives it a JSON object on stdin whose
// background_tasks lists what will wake the session again. The session is marked waiting while
// that list is not empty.
func StopHook(stateDir string, stdin []byte) error {
	var in struct {
		SessionID       string            `json:"session_id"`
		BackgroundTasks []json.RawMessage `json:"background_tasks"`
	}
	if err := json.Unmarshal(stdin, &in); err != nil {
		return err
	}
	if !uuidLike.MatchString(in.SessionID) {
		return errors.New("runner-hook: no session id")
	}
	mark := (&Claude{StateDir: stateDir}).waitingMark(in.SessionID)
	if len(in.BackgroundTasks) == 0 {
		if err := os.Remove(mark); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mark), 0o700); err != nil {
		return err
	}
	return os.WriteFile(mark, nil, 0o600)
}

// Hook is the SessionEnd hook: it records why the session ended (Claude Code gives the hook a
// JSON object with session_id and reason on stdin).
func Hook(stateDir string, stdin []byte) error {
	var in struct {
		SessionID string `json:"session_id"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(stdin, &in); err != nil {
		return err
	}
	if !uuidLike.MatchString(in.SessionID) {
		return errors.New("runner-hook: no session id")
	}
	dir := filepath.Join(stateDir, "ended")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	reason := in.Reason
	if reason == "" {
		reason = "ended"
	}
	return os.WriteFile(filepath.Join(dir, in.SessionID), []byte("session ended: "+reason), 0o600)
}

var uuidLike = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// shellQuote quotes for the hook's command line (Claude Code runs hooks through a shell).
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// redact keeps tokens out of an error that may echo the command.
func redact(err error, secrets ...string) error {
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	return errors.New(msg)
}

// ToolPath is the PATH a reviewer's tests run with: the toolchains in the user's home (cargo,
// uv, Go's own) before the system's, since a user unit's PATH often has none of them.
func ToolPath(home string) string {
	return strings.Join([]string{filepath.Join(home, ".cargo", "bin"), filepath.Join(home, ".local", "bin"),
		filepath.Join(home, "go", "bin"), "/usr/local/go/bin", "/usr/local/bin", "/usr/bin", "/bin"}, ":")
}

// ReviewEnv is a reviewer's environment: no GitHub token and no way to push.
func ReviewEnv() map[string]string {
	// A reviewer runs as the owner's user with no sandbox, so the
	// owner's credentials on disk are hidden too: gh reads a configuration folder that does not
	// exist (not ~/.config/gh, which holds the owner's login), git reads no global or system
	// configuration (no credential helper, no url rewrites), and no SSH agent is reachable.
	// sccache off: a review builds on its own.
	return map[string]string{"GH_TOKEN": "", "GITHUB_TOKEN": "", "GIT_SSH_COMMAND": "false",
		"GH_CONFIG_DIR": "/nonexistent/coordinator-reviewer-gh", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"SSH_AUTH_SOCK":    "",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "",
		"RUSTC_WRAPPER": "", "CARGO_BUILD_RUSTC_WRAPPER": "", "CARGO_NET_OFFLINE": "true"}
}

// reviewDirPrefix starts the name of a reviewer's private folder in its worktree.
const reviewDirPrefix = ".coordinator-review-"

// reviewerEnv is a reviewer's environment, whatever its provider: ReviewEnv, the toolchains, and
// temporary files and build output in a folder of its own in the worktree (new, a name nobody
// chose), so no review reads another's and all of it goes when the worktree is removed. It makes
// that folder, priv, where a provider may add what is its own.
func reviewerEnv(worktree, home string) (env map[string]string, priv string, err error) {
	priv, err = os.MkdirTemp(worktree, reviewDirPrefix)
	if err != nil {
		return nil, "", err
	}
	env = ReviewEnv()
	env["PATH"], env["GOFLAGS"] = ToolPath(home), "-mod=readonly"
	sccacheEnv(env, worktree)
	if err := outputDirs(priv, env); err != nil {
		return nil, "", err
	}
	return env, priv, nil
}

// outputDirs sets env's temporary files and build output to folders in priv, and makes them.
func outputDirs(priv string, env map[string]string) error {
	for key, dir := range map[string]string{"TMPDIR": "tmp", "GOCACHE": "go-build", "CARGO_TARGET_DIR": "cargo-target"} {
		env[key] = filepath.Join(priv, dir)
		if err := ownDir(env[key]); err != nil {
			return err
		}
	}
	return nil
}

// ownDir makes the folder path, or closes the one made before to other users (closeDir).
func ownDir(path string) error {
	err := os.Mkdir(path, 0o700)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return closeDir(path)
}

// closeDir closes the folder path to other users. A link or a file there is refused.
func closeDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", path)
	}
	return os.Chmod(path, 0o700)
}

// WorkerEnv is a worker's environment for GitHub: the worker's token, used by gh and, through
// gh's credential helper, by git over HTTPS. The checkouts' remotes are SSH (the owner's key,
// which can push anywhere), so git is made to use HTTPS for github.com, and SSH is refused: a
// worker can only do what its token allows (push branches, open pull requests).
func WorkerEnv(githubToken string) map[string]string {
	return map[string]string{
		"GH_TOKEN":           githubToken,
		"GIT_SSH_COMMAND":    "false",
		"GIT_CONFIG_COUNT":   "3",
		"GIT_CONFIG_KEY_0":   "url.https://github.com/.insteadOf",
		"GIT_CONFIG_VALUE_0": "git@github.com:",
		"GIT_CONFIG_KEY_1":   "credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_1": "", // drops the helpers configured before
		"GIT_CONFIG_KEY_2":   "credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_2": "!gh auth git-credential",
	}
}

// sessionEnv is a worker session's environment, whatever its provider: WorkerEnv, the public
// identity, the hooks that check its pushes, and temporary files and build output in the private
// folder of its worktree, priv. The runner has made that folder for the claim (makeWorkerDir):
// here it and what an earlier session left in it are closed to other users. git ignores it whole,
// so nothing in it is committed.
func sessionEnv(githubToken string, s Spec) (env map[string]string, priv string, err error) {
	priv = filepath.Join(s.Worktree, workerDir)
	if err := closeDir(priv); err != nil {
		return nil, "", err
	}
	// Claude Code's folder too, whichever provider this session is: an earlier one may have left it.
	if err := closeDir(filepath.Join(priv, claudeDir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, "", err
	}
	if err := writeNew(filepath.Join(priv, ".gitignore"), "*\n"); err != nil {
		return nil, "", err
	}
	env = PublicEnv(WorkerEnv(githubToken), s.Payload.Public)
	if s.Hooks != "" {
		n, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
		env["GIT_CONFIG_KEY_"+strconv.Itoa(n)], env["GIT_CONFIG_VALUE_"+strconv.Itoa(n)] = "core.hooksPath", s.Hooks
		env["GIT_CONFIG_COUNT"] = strconv.Itoa(n + 1)
	}
	if err := outputDirs(priv, env); err != nil {
		return nil, "", err
	}
	sccacheEnv(env, s.Worktree)
	return env, priv, nil
}

// writeNew writes a new file at path in place of what is there, so that a link there is not
// written through.
func writeNew(path, content string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}

// PublicEnv is env with, in a public repository, its commits made as the public identity (author
// and committer), whatever the user's git configuration says.
func PublicEnv(env map[string]string, id *dispatch.Identity) map[string]string {
	if id == nil {
		return env
	}
	out := maps.Clone(env)
	out["GIT_AUTHOR_NAME"], out["GIT_AUTHOR_EMAIL"] = id.Name, id.Email
	out["GIT_COMMITTER_NAME"], out["GIT_COMMITTER_EMAIL"] = id.Name, id.Email
	return out
}
