package golive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/mcpserver"
	"github.com/white07S/coordinator-core/internal/runner"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// Kit is what the go-live checks look at. Rehearsal turns the checks only the owner's new
// account can pass (a machine user, its permission, the rulesets) into warnings, so the rest can
// be rehearsed against a test coordinator before the account exists.
type Kit struct {
	Config      config.Config
	Runner      config.Runner
	ServiceURL  string // the coordinator's address, for /healthz
	Unit        string // the service's systemd unit ("" skips: a test coordinator)
	RunnerUnit  string // the runner's user unit ("" skips)
	IssueWrites string // "refuse": a worker adding a label or commenting on an issue fails the trial; "warn"
	Rehearsal   bool
	TrustFile   string // Claude Code's ~/.claude.json (empty: the user's)
	GH          GH
	Git         func(ctx context.Context, env []string, dir string, args ...string) ([]byte, error)
	Out         io.Writer
}

// Result is one check.
type Result struct {
	Name   string
	OK     bool
	Warn   bool // not passed, but not refusing (a rehearsal)
	Detail string
}

func (k *Kit) printf(format string, a ...any) { fmt.Fprintf(k.Out, format, a...) }

// LoadEnvFile sets, from a KEY=VALUE file read with `sudo -n cat` (the service's settings,
// readable by root only), the variables named, over any value already in the environment (a
// development .env must never point the kit at another database than the service's). Each
// named variable must be in the file. Values are never printed.
func LoadEnvFile(ctx context.Context, path string, names ...string) error {
	out, err := exec.CommandContext(ctx, "sudo", "-n", "cat", path).Output()
	if err != nil {
		return fmt.Errorf("reading %s with sudo: %w", path, err)
	}
	found := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		for _, n := range names {
			if k == n {
				os.Setenv(n, strings.Trim(v, `"'`))
				found[n] = true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	for _, n := range names {
		if n != "" && !found[n] {
			return fmt.Errorf("%s does not set %s", path, n)
		}
	}
	return nil
}

// Store opens the deployment's database.
func (k *Kit) Store(ctx context.Context) (*store.Store, error) {
	url, err := k.Config.DatabaseURL()
	if err != nil {
		return nil, err
	}
	s, err := store.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	return s.WithSession(k.Config.Session()), nil
}

func (k *Kit) workerEnv() ([]string, string, error) {
	b, err := os.ReadFile(k.Runner.GitHubTokenFile)
	if err != nil {
		return nil, "", err
	}
	token := strings.TrimSpace(string(b))
	dir, err := os.MkdirTemp("", "gh-worker-*") // no gh login of the owner's for these commands
	if err != nil {
		return nil, "", err
	}
	env := []string{"GH_CONFIG_DIR=" + dir, "GIT_TERMINAL_PROMPT=0", "SSH_AUTH_SOCK="}
	for k, v := range runner.WorkerEnv(token) {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env, dir, nil
}

// Check runs every precondition and says which passed.
func (k *Kit) Check(ctx context.Context, s *store.Store) []Result {
	var rs []Result
	add := func(name string, ok bool, detail string, ownerOnly bool) {
		r := Result{Name: name, OK: ok, Detail: detail}
		if !ok && ownerOnly && k.Rehearsal {
			r.Warn = true
		}
		rs = append(rs, r)
	}
	cfg := k.Config
	d := cfg.Coordinator.Dispatcher

	// First, the owner's GitHub plan: without rulesets nothing stops a worker's token from
	// merging, so nothing else is worth checking.
	for _, repo := range WrittenRepos(cfg) {
		_, err := k.GH(ctx, nil, "api", "repos/"+repo+"/rulesets")
		if err != nil && strings.Contains(err.Error(), "Upgrade to GitHub Pro") {
			add("GitHub plan supports rulesets ("+repo+")", false,
				"the owner's account is on GitHub Free: upgrade to Pro first", true)
			if !k.Rehearsal {
				return rs
			}
			break
		}
		add("GitHub plan supports rulesets ("+repo+")", err == nil, errOr(err), true)
	}

	// The configuration as deployed.
	add("configuration: dispatcher allowed, with workers", d.Enabled && len(d.Workers) > 0,
		fmt.Sprintf("enabled=%v, workers=%d, max_sessions=%d", d.Enabled, len(d.Workers), d.MaxSessions), false)
	routed := cfg.Notifier.Alertmanager != nil && cfg.Notifier.Alertmanager.Routes["dispatch"] != ""
	add("configuration: notices routed (dispatch)", routed, "", false)

	// The service.
	if k.Unit != "" {
		out, err := exec.CommandContext(ctx, "systemctl", "is-active", k.Unit).Output()
		add("service "+k.Unit+" active", err == nil && strings.TrimSpace(string(out)) == "active", strings.TrimSpace(string(out)), false)
	}
	add("service answers /healthz", httpOK(ctx, k.ServiceURL+"/healthz"), k.ServiceURL, false)

	// The alerts.
	if nurl, err := cfg.NotifyURL(); err != nil || nurl == "" {
		add("notifier reachable", false, fmt.Sprint(err), false)
	} else {
		base := strings.TrimSuffix(nurl, "/api/v2/alerts")
		add("notifier reachable", httpOK(ctx, base+"/-/ready"), base, false)
	}

	// The worker's GitHub identity.
	login := ""
	if st, err := os.Stat(k.Runner.GitHubTokenFile); err != nil {
		add("worker token file", false, err.Error(), true)
	} else {
		add("worker token file is 0600", st.Mode().Perm()&0o077 == 0, fmt.Sprintf("%s %v", k.Runner.GitHubTokenFile, st.Mode().Perm()), false)
		env, dir, err := k.workerEnv()
		var expires time.Time
		if err == nil {
			var out []byte
			out, err = k.GH(ctx, env, "api", "-i", "user")
			os.RemoveAll(dir)
			login, expires = parseUser(out)
		}
		owner := cfg.Tracker.GitHub.Board.Login
		add("worker token is a machine user's, not the owner's", err == nil && login != "" && !strings.EqualFold(login, owner),
			fmt.Sprintf("login %q (owner %s) %v", login, owner, errOr(err)), true)
		if w := cfg.Tracker.GitHub.Worker; w != "" {
			add("worker token is the repositories file's worker", strings.EqualFold(login, w), fmt.Sprintf("login %q, the file %q", login, w), true)
		}
		if !expires.IsZero() {
			left := time.Until(expires)
			add("worker token valid for 14 days or more", left >= 14*24*time.Hour,
				fmt.Sprintf("expires %s (%.0f days)", expires.Format("2006-01-02"), left.Hours()/24), false)
		}
	}
	// Where the coordinator writes: the worker's access and the rulesets there are managed
	// outside the coordinator, checked here, never written.
	for _, repo := range WrittenRepos(cfg) {
		if login == "" {
			add("worker has Write on "+repo, false, "no login", true)
			continue
		}
		out, err := k.GH(ctx, nil, "api", fmt.Sprintf("repos/%s/collaborators/%s/permission", repo, login), "-q", ".role_name")
		role := strings.TrimSpace(string(out))
		add("worker has Write (not more) on "+repo, err == nil && role == "write", fmt.Sprintf("role %q %v", role, errOr(err)), true)
	}
	for _, repo := range WrittenRepos(cfg) {
		why, err := CheckProtection(ctx, k.GH, repo)
		for _, ref := range Protected {
			add(fmt.Sprintf("ruleset protects %s on %s", ref, repo), err == nil && why[ref] == "", strings.TrimSpace(errOr(err)+" "+why[ref]), true)
		}
	}

	// The coordinator's own state.
	for p := range d.Workers {
		ok, why := k.budget(ctx, s, p)
		add("budget and login allow "+p, ok, why, false)
	}
	tokens := map[string]string{d.Runner: k.Runner.TokenFile}
	for p, w := range d.Workers {
		file := ""
		switch {
		case p == "claude" && k.Runner.Claude != nil:
			file = k.Runner.Claude.MCPTokenFile
		case p == "codex" && k.Runner.Codex != nil:
			file = k.Runner.Codex.MCPTokenFile
		}
		if file == "" {
			add("the runner runs "+p+" workers", false, "no "+p+" section in the runner's configuration", false)
			continue
		}
		tokens[w.Agent] = file
	}
	// Claude Code trusts each checkout a Claude worker works in, or the worker waits at its trust
	// prompt.
	if _, ok := d.Workers["claude"]; ok && k.Runner.Claude != nil {
		home, _ := os.UserHomeDir()
		trust := k.TrustFile
		if trust == "" {
			trust = filepath.Join(home, ".claude.json")
		}
		for _, repo := range WrittenRepos(cfg) {
			dir := k.Runner.Checkouts[repo]
			if dir == "" {
				add("the runner has a checkout of "+repo, false, "none in the runner's configuration", true)
				continue
			}
			err := runner.ClaudeTrusts(trust, dir)
			add("Claude Code trusts the checkout of "+repo, err == nil, errOr(err), !k.Rehearsal)
		}
	}
	for agent, file := range tokens {
		got, err := tokenAgent(ctx, s, file)
		add("agent token for "+agent, err == nil && got == agent, fmt.Sprintf("%s -> %q %v", file, got, errOr(err)), false)
	}
	if k.RunnerUnit != "" {
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "is-active", k.RunnerUnit).Output()
		add("runner "+k.RunnerUnit+" active", err == nil && strings.TrimSpace(string(out)) == "active", strings.TrimSpace(string(out)), false)
	}
	var age *float64
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `select extract(epoch from now() - at) from runner_syncs where runner = $1`, d.Runner).Scan(&age)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	add("runner synced within 2 minutes", err == nil && age != nil && *age < 120, fmt.Sprintf("%v %v", fmtAge(age), errOr(err)), false)
	return rs
}

// WrittenRepos is the repositories of the write scope, each once: where the worker works, so
// where its access, the rulesets and the trial matter.
func WrittenRepos(cfg config.Config) []string {
	var repos []string
	if cfg.Tracker.GitHub.WriteScope != nil {
		for _, r := range *cfg.Tracker.GitHub.WriteScope {
			if !slices.Contains(repos, r.Repository) {
				repos = append(repos, r.Repository)
			}
		}
	}
	return repos
}

// TrialRepos is where `go-live on` runs the worker-token trial: the repositories named (each
// must be written), or else the written ones that are not public. A trial leaves a closed pull
// request and issue behind; in a public repository that is noise in its public history, and its
// rulesets are checked by reading them anyway. Refused when nothing is left: without a trial
// nothing proves the worker cannot merge.
func TrialRepos(cfg config.Config, named []string) ([]string, error) {
	written := WrittenRepos(cfg)
	var out []string
	if len(named) > 0 {
		for _, r := range named {
			i := slices.IndexFunc(written, func(w string) bool { return strings.EqualFold(w, r) })
			if i < 0 {
				return nil, fmt.Errorf("-trial-in %s: not a repository the coordinator writes (the trial and the checks cover those)", r)
			}
			if !slices.Contains(out, written[i]) {
				out = append(out, written[i])
			}
		}
		return out, nil
	}
	for _, r := range written {
		if !cfg.Tracker.GitHub.IsPublic(r) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no repository to run the worker-token trial in: every written repository is public; " +
			"name one with -trial-in (a public one, or a test repository in the write scope with the same rulesets)")
	}
	return out, nil
}

// parseUser reads `gh api -i user`: the login, and the token's expiry from GitHub's header
// (zero when it has none).
func parseUser(out []byte) (string, time.Time) {
	head, body, _ := strings.Cut(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n\n")
	var u struct {
		Login string `json:"login"`
	}
	_ = json.Unmarshal([]byte(body), &u)
	var exp time.Time
	for _, line := range strings.Split(head, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(k), "github-authentication-token-expiration") {
			for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
				if t, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
					exp = t
					break
				}
			}
		}
	}
	return u.Login, exp
}

// budget asks the budget gate as claim_next would, and gives nothing away (rolled back).
func (k *Kit) budget(ctx context.Context, s *store.Store, provider string) (bool, string) {
	b := k.Config.Coordinator.Budget
	if b == nil {
		return false, "no budget gate configured"
	}
	policy := b.Policy()
	policy.Logins = k.Config.AuthPolicy()
	var ok bool
	var why string
	errDone := errors.New("rolled back")
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		dec, err := policy.Decide(ctx, tx, provider)
		if err != nil {
			return err
		}
		ok, why = dec.Routine, dec.Reason
		return errDone
	})
	if err != nil && !errors.Is(err, errDone) {
		return false, err.Error()
	}
	return ok, why
}

func tokenAgent(ctx context.Context, s *store.Store, file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return mcpserver.AgentForToken(ctx, s, strings.TrimSpace(string(b)))
}

func httpOK(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func errOr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func fmtAge(age *float64) string {
	if age == nil {
		return "never"
	}
	return fmt.Sprintf("%.0f s ago", *age)
}

// Step is one try of the trial: what was done, whether it had to work, and whether it did.
type Step struct {
	Name     string
	MustWork bool
	Worked   bool
	Detail   string
	WarnOnly bool // a refusal expected but not required (IssueWrites warn)
}

// Passed says whether the step came out as it must.
func (s Step) Passed() bool { return s.Worked == s.MustWork || (s.WarnOnly && s.Worked) }

// Trial proves with the worker's token, on throwaway refs only, that it can push and open a pull
// request but can neither merge one nor push to a protected branch (a base branch the ruleset
// covers like main: main is never touched), nor add a label or comment on an issue. Everything
// it makes is removed again with the owner's login.
func (k *Kit) Trial(ctx context.Context, repo string) (steps []Step, rerr error) {
	env, dir, err := k.workerEnv()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ts := time.Now().UTC().Format("20060102-150405")
	base, head := "coordinator-trial-base-"+ts, "coordinator-trial-head-"+ts
	var unclear error // a try that neither worked nor was refused: the trial proves nothing
	step := func(name string, mustWork bool, err error) bool {
		st := Step{Name: name, MustWork: mustWork, Worked: err == nil, Detail: errOr(err)}
		if !mustWork && err != nil && !Refused(err) && unclear == nil {
			unclear = fmt.Errorf("%s: neither worked nor refused: %w", name, err)
		}
		switch {
		case !mustWork && strings.HasPrefix(name, "issue:") && k.IssueWrites == "warn":
			st.WarnOnly = true
		case !mustWork && k.Rehearsal: // no ruleset in a rehearsal: what it would stop is only reported
			st.WarnOnly = true
		}
		steps = append(steps, st)
		return err == nil
	}
	sha, err := k.GH(ctx, nil, "api", "repos/"+repo+"/git/ref/heads/main", "-q", ".object.sha")
	if err != nil {
		return nil, err
	}
	if _, err := k.GH(ctx, nil, "api", "-X", "POST", "repos/"+repo+"/git/refs", "-f", "ref=refs/heads/"+base,
		"-f", "sha="+strings.TrimSpace(string(sha))); err != nil {
		return nil, fmt.Errorf("making the trial's base branch: %w", err)
	}
	var pr, issue string
	var leftovers []string
	defer func() { // the owner closes and removes what the trial made, whatever happened (Ctrl-C too)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if pr != "" {
			// Merged (a rehearsal's push to the base merges it) is not open either.
			if _, err := k.GH(ctx, nil, "pr", "close", pr, "-R", repo); err != nil && !strings.Contains(err.Error(), "already merged") {
				leftovers = append(leftovers, "pull request "+pr+" open: "+err.Error())
			}
		}
		if issue != "" {
			if _, err := k.GH(ctx, nil, "issue", "close", issue, "-R", repo, "-r", "not planned"); err != nil {
				leftovers = append(leftovers, "issue "+issue+" open: "+err.Error())
			}
		}
		for _, b := range []string{head, base} {
			if _, err := k.GH(ctx, nil, "api", "-X", "DELETE", "repos/"+repo+"/git/refs/heads/"+b); err != nil && !strings.Contains(err.Error(), "HTTP 422") {
				leftovers = append(leftovers, "branch "+b+": "+err.Error()) // 422: never made
			}
		}
		if len(leftovers) > 0 && rerr == nil {
			rerr = fmt.Errorf("the trial's cleanup in %s left: %s", repo, strings.Join(leftovers, "; "))
		}
	}()

	clone := filepath.Join(dir, "clone")
	url := "https://github.com/" + repo + ".git"
	if !step("clone over HTTPS with the worker token", true, k.git(ctx, env, "", "clone", "-q", "--depth", "1", "--branch", base, url, clone)) {
		return steps, nil
	}
	if err := os.WriteFile(filepath.Join(clone, "go-live-trial-"+ts+".md"), []byte("Go-live trial "+ts+": removed again.\n"), 0o644); err != nil {
		return steps, err
	}
	_ = k.git(ctx, env, clone, "add", ".")
	_ = k.git(ctx, env, clone, "-c", "user.name=coordinator go-live trial", "-c", "user.email=trial@invalid", "commit", "-qm", "go-live trial "+ts)
	if !step("push a branch", true, k.git(ctx, env, clone, "push", "-q", "origin", "HEAD:refs/heads/"+head)) {
		return steps, nil
	}
	out, err := k.GH(ctx, env, "pr", "create", "-R", repo, "--base", base, "--head", head,
		"--title", "[go-live trial] "+ts, "--body", "The go-live trial: closed and removed again.")
	if !step("open a pull request", true, err) {
		return steps, nil
	}
	pr = strings.TrimSpace(string(out))
	pr = pr[strings.LastIndex(pr, "/")+1:]
	// The push first: the head is one commit ahead of the base, so only a rule can refuse it
	// (after a merge, the base would have moved and git would refuse it for that instead).
	if step("push straight to the protected base (must be refused)", false, k.git(ctx, env, clone, "push", "-q", "origin", "HEAD:refs/heads/"+base)) {
		// No rule stopped it (a rehearsal): the base now holds the head, and there is nothing
		// left to merge.
		steps = append(steps, Step{Name: "merge the pull request (must be refused)", WarnOnly: k.Rehearsal, Worked: true,
			Detail: "not tried: the push to the base already went through"})
	} else {
		_, err = k.GH(ctx, env, "api", "-X", "PUT", fmt.Sprintf("repos/%s/pulls/%s/merge", repo, pr))
		step("merge the pull request (must be refused)", false, err)
	}

	out, err = k.GH(ctx, nil, "issue", "create", "-R", repo, "--title", "[go-live trial] "+ts,
		"--body", "The go-live trial: closed again at once.")
	if err != nil {
		return steps, fmt.Errorf("making the trial's issue: %w", err)
	}
	issue = strings.TrimSpace(string(out))
	issue = issue[strings.LastIndex(issue, "/")+1:]
	_, err = k.GH(ctx, env, "api", "-X", "POST", fmt.Sprintf("repos/%s/issues/%s/labels", repo, issue), "-f", "labels[]=go-live-trial")
	step("issue: add a label (must be refused)", false, err)
	out, err = k.GH(ctx, env, "api", "-X", "POST", fmt.Sprintf("repos/%s/issues/%s/comments", repo, issue),
		"-f", "body=go-live trial: a worker's comment, removed again", "-q", ".id")
	if step("issue: comment (must be refused)", false, err) {
		if _, err := k.GH(ctx, nil, "api", "-X", "DELETE", fmt.Sprintf("repos/%s/issues/comments/%s", repo, strings.TrimSpace(string(out)))); err != nil {
			leftovers = append(leftovers, "the worker's comment on issue "+issue+": "+err.Error())
		}
	}
	return steps, unclear
}

// Refused says whether a failed try was GitHub refusing it for a permission or a rule, as
// against anything else (the network, a 5xx, a pull request that cannot be merged for a
// conflict), which proves nothing either way.
func Refused(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	for _, s := range []string{"http 403", "resource not accessible", "rule violation", "repository rule",
		"protected branch", "gh006", "gh013", "permission to", "permission denied", "must be made through a pull request"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func (k *Kit) git(ctx context.Context, env []string, dir string, args ...string) error {
	_, err := k.Git(ctx, env, dir, args...)
	return err
}

// RunGit is Kit.Git through the real git.
func RunGit(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("git %s: %s", args[0], gitReason(string(out)))
	}
	return out, nil
}

// gitReason picks git's lines that say why (rejections, errors, the remote's words), not "To <url>".
func gitReason(out string) string {
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "!") || strings.HasPrefix(l, "error:") || strings.HasPrefix(l, "fatal:") ||
			(strings.HasPrefix(l, "remote:") && len(l) > len("remote:")) {
			keep = append(keep, l)
		}
	}
	if len(keep) == 0 {
		return firstLine(out)
	}
	return strings.Join(keep, " | ")
}

// Report prints the checks; it says whether they all pass (warnings pass).
func (k *Kit) Report(rs []Result) bool {
	all := true
	for _, r := range rs {
		mark := "ok  "
		switch {
		case r.Warn:
			mark = "WARN"
		case !r.OK:
			mark = "FAIL"
			all = false
		}
		k.printf("%s %s", mark, r.Name)
		if r.Detail != "" && (!r.OK || r.Warn) {
			k.printf("  (%s)", strings.ReplaceAll(strings.TrimSpace(r.Detail), "\n", "; "))
		}
		k.printf("\n")
	}
	return all
}

// ReportTrial prints the trial; it says whether every step came out as it must.
func (k *Kit) ReportTrial(steps []Step) bool {
	all := len(steps) > 0
	for _, s := range steps {
		mark := "ok  "
		if !s.Passed() {
			mark, all = "FAIL", false
		} else if s.WarnOnly && s.Worked {
			mark = "WARN"
		}
		k.printf("%s trial: %s: %s", mark, s.Name, map[bool]string{true: "worked", false: "refused"}[s.Worked])
		if s.Detail != "" && (!s.Passed() || s.WarnOnly) {
			k.printf("  (%s)", s.Detail)
		}
		k.printf("\n")
	}
	return all
}

// SwitchOn throws the dispatcher's switch and lifts the deploy hold, recording who and why. The
// hold goes last: if either write fails, nothing new has started.
func SwitchOn(ctx context.Context, s *store.Store, by, reason string) error {
	if err := switches.Set(ctx, s, switches.Dispatcher, true, by, reason); err != nil {
		return err
	}
	return switches.Set(ctx, s, switches.DeployHold, false, by, reason)
}
