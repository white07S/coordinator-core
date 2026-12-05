package golive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/config"
)

// fakeGH answers the rulesets API: the list, then each ruleset by id.
func fakeGH(list string, byID map[string]string, fail error) GH {
	return func(_ context.Context, env []string, args ...string) ([]byte, error) {
		if fail != nil {
			return nil, fail
		}
		if strings.HasSuffix(args[1], "/rulesets") {
			var ids []struct{ ID int64 }
			_ = json.Unmarshal([]byte(list), &ids)
			var b strings.Builder
			for _, x := range ids { // as `--jq '.[].id'` answers
				fmt.Fprintln(&b, x.ID)
			}
			return []byte(b.String()), nil
		}
		return []byte(byID[args[1][strings.LastIndex(args[1], "/")+1:]]), nil
	}
}

// The rulesets as the deployment sets them, in GitHub's answer.
const protectMain = `{"name": "main", "target": "branch", "enforcement": "active",
	"bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "pull_request"}],
	"conditions": {"ref_name": {"include": ["~DEFAULT_BRANCH"], "exclude": []}},
	"rules": [{"type": "deletion"}, {"type": "non_fast_forward"}, {"type": "update", "parameters": {"update_allows_fetch_and_merge": false}},
		{"type": "pull_request", "parameters": {"required_approving_review_count": 0, "allowed_merge_methods": ["merge"]}}]}`

const protectBases = `{"name": "bases", "target": "branch", "enforcement": "active",
	"bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}],
	"conditions": {"ref_name": {"include": ["refs/heads/coordinator-trial-base-*"], "exclude": []}},
	"rules": [{"type": "deletion"}, {"type": "non_fast_forward"}, {"type": "update"}, {"type": "pull_request", "parameters": {"allowed_merge_methods": ["merge"]}}]}`

// Protected: both patterns covered by an active ruleset with a PR rule (merge commits only), no
// force pushes and only Admin bypassing; anything less is named; no Pro is said.
func TestCheckProtection(t *testing.T) {
	ctx := context.Background()
	both := `[{"id": 1}, {"id": 2}]`
	why, err := CheckProtection(ctx, fakeGH(both, map[string]string{"1": protectMain, "2": protectBases}, nil), "o/r")
	if err != nil || len(why) != 0 {
		t.Fatalf("protected: %v %v", why, err)
	}
	why, _ = CheckProtection(ctx, fakeGH(`[]`, nil, nil), "o/r")
	if len(why) != 2 || why["~DEFAULT_BRANCH"] != "no ruleset" {
		t.Fatalf("none: %v", why)
	}
	for name, bad := range map[string]struct{ from, to, want string }{
		"evaluate":   {`"enforcement": "active"`, `"enforcement": "evaluate"`, "enforcement"},
		"squash":     {`"allowed_merge_methods": ["merge"]`, `"allowed_merge_methods": ["merge", "squash"]`, "merge commits only"},
		"force push": {`{"type": "non_fast_forward"}, `, ``, "force pushes"},
		"write role": {`"actor_id": 5,`, `"actor_id": 4,`, "not only Admin"},
		"no update":  {`{"type": "update", "parameters": {"update_allows_fetch_and_merge": false}},`, ``, "updates not restricted"},
		"excludes":   {`"exclude": []`, `"exclude": ["refs/heads/main"]`, "excludes"},
		"hidden":     {`"bypass_actors": [{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "pull_request"}],`, ``, "not shown"},
	} {
		one := strings.Replace(protectMain, bad.from, bad.to, 1)
		why, err := CheckProtection(ctx, fakeGH(both, map[string]string{"1": one, "2": protectBases}, nil), "o/r")
		if err != nil || !strings.Contains(why["~DEFAULT_BRANCH"], bad.want) || why["refs/heads/coordinator-trial-base-*"] != "" {
			t.Errorf("%s: %v %v", name, why, err)
		}
	}
	if _, err := CheckProtection(ctx, fakeGH(``, nil, errors.New("gh api: Upgrade to GitHub Pro or make this repository public")), "o/r"); !errors.Is(err, ErrNeedsPro) {
		t.Fatalf("%v", err)
	}
}

// trialGH plays GitHub for the trial: what the worker may do is set by allow.
type trialGH struct {
	allow map[string]bool // merge, label, comment
	calls []string
}

func (g *trialGH) run(_ context.Context, env []string, args ...string) ([]byte, error) {
	worker := false
	for _, e := range env {
		worker = worker || strings.HasPrefix(e, "GH_TOKEN=")
	}
	line := strings.Join(args, " ")
	who := "owner"
	if worker {
		who = "worker"
	}
	g.calls = append(g.calls, who+": "+line)
	switch {
	case strings.Contains(line, "git/ref/heads/main"):
		return []byte("abc\n"), nil
	case args[0] == "pr" && args[1] == "create":
		return []byte("https://github.com/o/r/pull/12\n"), nil
	case args[0] == "issue" && args[1] == "create":
		return []byte("https://github.com/o/r/issues/13\n"), nil
	case strings.Contains(line, "/merge"):
		if !g.allow["merge"] {
			return nil, errors.New("gh api: Repository rule violations found (HTTP 405)")
		}
	case strings.Contains(line, "/labels") && worker:
		if !g.allow["label"] {
			return nil, errors.New("gh api: Resource not accessible (HTTP 403)")
		}
	case strings.Contains(line, "/comments") && worker:
		if !g.allow["comment"] {
			return nil, errors.New("gh api: Resource not accessible (HTTP 403)")
		}
		return []byte("77\n"), nil
	}
	return nil, nil
}

func trialKit(t *testing.T, g *trialGH, pushBase bool, writes string) *Kit {
	dir := t.TempDir()
	tok := filepath.Join(dir, "tok")
	if err := os.WriteFile(tok, []byte("worker-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Kit{Runner: config.Runner{GitHubTokenFile: tok}, IssueWrites: writes, GH: g.run, Out: &bytes.Buffer{},
		Git: func(_ context.Context, env []string, dir string, args ...string) ([]byte, error) {
			if !slices.Contains(env, "GH_TOKEN=worker-secret") || !slices.Contains(env, "GIT_SSH_COMMAND=false") {
				return nil, errors.New("git without the worker's environment")
			}
			if args[0] == "clone" {
				return nil, os.MkdirAll(args[len(args)-1], 0o755)
			}
			if args[0] == "push" && strings.HasSuffix(args[len(args)-1], "coordinator-trial-base-"+args[len(args)-1][len("HEAD:refs/heads/coordinator-trial-base-"):]) &&
				strings.Contains(args[len(args)-1], "trial-base") && !pushBase {
				return nil, errors.New("git push: ! [remote rejected] HEAD -> base (push declined due to repository rule violations)")
			}
			return nil, nil
		}}
}

// A worker that can push and open a PR but not merge, push to the protected base, label or
// comment passes; everything the trial made is removed again by the owner, main never touched.
func TestTrialPasses(t *testing.T) {
	g := &trialGH{allow: map[string]bool{}}
	k := trialKit(t, g, false, "refuse")
	steps, err := k.Trial(context.Background(), "o/r")
	if err != nil || !k.ReportTrial(steps) || len(steps) != 7 || steps[3].Name != "push straight to the protected base (must be refused)" {
		t.Fatalf("%v %+v", err, steps)
	}
	all := strings.Join(g.calls, "\n")
	for _, want := range []string{"owner: pr close 12", "owner: issue close 13", "owner: api -X DELETE repos/o/r/git/refs/heads/coordinator-trial-head-",
		"owner: api -X DELETE repos/o/r/git/refs/heads/coordinator-trial-base-", "worker: api -X PUT repos/o/r/pulls/12/merge"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in\n%s", want, all)
		}
	}
	for _, c := range g.calls { // main is only read (for the base's commit), never written
		if (strings.Contains(c, "heads/main") && strings.Contains(c, "-X")) || strings.Contains(c, "--base main") {
			t.Fatalf("main written: %s", c)
		}
	}
}

// A worker that can merge fails the trial; one that can comment fails it unless issue writes only
// warn, and its comment is removed again.
func TestTrialRefuses(t *testing.T) {
	g := &trialGH{allow: map[string]bool{"merge": true}}
	k := trialKit(t, g, false, "refuse")
	steps, _ := k.Trial(context.Background(), "o/r")
	if k.ReportTrial(steps) {
		t.Fatal("a worker that merges passed")
	}
	g = &trialGH{allow: map[string]bool{"comment": true, "label": true}}
	k = trialKit(t, g, false, "refuse")
	steps, _ = k.Trial(context.Background(), "o/r")
	if k.ReportTrial(steps) {
		t.Fatal("a worker that comments passed")
	}
	if !strings.Contains(strings.Join(g.calls, "\n"), "owner: api -X DELETE repos/o/r/issues/comments/77") {
		t.Fatalf("its comment stays: %v", g.calls)
	}
	g = &trialGH{allow: map[string]bool{"comment": true, "label": true}}
	k = trialKit(t, g, false, "warn")
	steps, _ = k.Trial(context.Background(), "o/r")
	if !k.ReportTrial(steps) || !strings.Contains(k.Out.(*bytes.Buffer).String(), "WARN trial: issue: comment") {
		t.Fatalf("warn: %s", k.Out.(*bytes.Buffer).String())
	}
	g = &trialGH{allow: map[string]bool{}}
	k = trialKit(t, g, true, "refuse")
	steps, _ = k.Trial(context.Background(), "o/r")
	if k.ReportTrial(steps) || steps[3].Passed() || steps[4].Passed() || strings.Contains(strings.Join(g.calls, "\n"), "/merge") {
		t.Fatalf("a worker that pushes to the protected base passed: %+v", steps)
	}
	// Push refused, merge allowed: fails on the merge.
	g = &trialGH{allow: map[string]bool{"merge": true}}
	k = trialKit(t, g, false, "refuse")
	steps, _ = k.Trial(context.Background(), "o/r")
	if k.ReportTrial(steps) || !steps[3].Passed() || steps[4].Passed() {
		t.Fatalf("push refused, merge allowed: %+v", steps)
	}
	// A rehearsal (no ruleset): the push goes through and the merge is not tried; both warn.
	g = &trialGH{allow: map[string]bool{}}
	k = trialKit(t, g, true, "warn")
	k.Rehearsal = true
	steps, err := k.Trial(context.Background(), "o/r")
	if err != nil || !k.ReportTrial(steps) || strings.Contains(strings.Join(g.calls, "\n"), "/merge") ||
		!strings.Contains(k.Out.(*bytes.Buffer).String(), "not tried") {
		t.Fatalf("rehearsal: %v %+v", err, steps)
	}
}

func TestGitReason(t *testing.T) {
	out := "To https://github.com/o/r.git\n ! [remote rejected] HEAD -> base (push declined due to repository rule violations)\nerror: failed to push some refs\n"
	if r := gitReason(out); !strings.Contains(r, "repository rule violations") || strings.Contains(r, "To https") {
		t.Fatalf("%q", r)
	}
}

// Report: a failure refuses; a warning (rehearsal) does not.
func TestReport(t *testing.T) {
	k := &Kit{Out: &bytes.Buffer{}}
	if k.Report([]Result{{Name: "a", OK: true}, {Name: "b", Warn: true}}) != true {
		t.Fatal("a warning refused")
	}
	if k.Report([]Result{{Name: "a", OK: true}, {Name: "c", Detail: "why"}}) {
		t.Fatal("a failure passed")
	}
}

// A merge that fails for another reason than a refusal (the network) proves nothing: the trial
// stops with an error rather than pass.
func TestTrialUnclear(t *testing.T) {
	g := &trialGH{allow: map[string]bool{}}
	k := trialKit(t, g, false, "refuse")
	run := k.GH
	k.GH = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "/merge") {
			return nil, errors.New("gh api: dial tcp: i/o timeout")
		}
		return run(ctx, env, args...)
	}
	if _, err := k.Trial(context.Background(), "o/r"); err == nil || !strings.Contains(err.Error(), "neither worked nor refused") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(strings.Join(g.calls, "\n"), "owner: pr close 12") {
		t.Fatal("not cleaned up after an unclear trial")
	}
}

// A trial whose cleanup fails says so (go-live then refuses).
func TestTrialCleanupFails(t *testing.T) {
	g := &trialGH{allow: map[string]bool{}}
	k := trialKit(t, g, false, "refuse")
	run := k.GH
	k.GH = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if args[0] == "pr" && args[1] == "close" {
			return nil, errors.New("gh pr: HTTP 502")
		}
		return run(ctx, env, args...)
	}
	if _, err := k.Trial(context.Background(), "o/r"); err == nil || !strings.Contains(err.Error(), "pull request 12 open") {
		t.Fatalf("%v", err)
	}
}

// Only a permission or a rule is a refusal.
func TestRefused(t *testing.T) {
	for msg, want := range map[string]bool{
		"gh api: Resource not accessible by personal access token (HTTP 403)":             true,
		"gh api: Repository rule violations found (HTTP 405)":                             true,
		"git push: ! [remote rejected] (push declined due to repository rule violations)": true,
		"gh api: Pull Request is not mergeable (HTTP 405)":                                false,
		"gh api: HTTP 502":      false,
		"dial tcp: i/o timeout": false,
	} {
		if Refused(errors.New(msg)) != want {
			t.Errorf("%q: %v", msg, !want)
		}
	}
}

// The worker's login and its token's expiry, from GitHub's answer.
func TestParseUser(t *testing.T) {
	out := "HTTP/2.0 200 OK\r\nGithub-Authentication-Token-Expiration: 2027-02-24 12:00:00 UTC\r\nX-Oauth-Scopes: repo\r\n\r\n{\"login\":\"acme-worker\"}"
	login, exp := parseUser([]byte(out))
	if login != "acme-worker" || exp.Format("2006-01-02") != "2027-02-24" {
		t.Fatalf("%q %v", login, exp)
	}
	if login, exp := parseUser([]byte("HTTP/2.0 200 OK\n\n{\"login\":\"x\"}")); login != "x" || !exp.IsZero() {
		t.Fatalf("%q %v", login, exp)
	}
}

// A merged trial PR (a rehearsal's push merges it) cannot be closed, and is no leftover.
func TestTrialMergedPRIsNoLeftover(t *testing.T) {
	g := &trialGH{allow: map[string]bool{}}
	k := trialKit(t, g, true, "warn")
	k.Rehearsal = true
	run := k.GH
	k.GH = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if args[0] == "pr" && args[1] == "close" {
			return nil, errors.New("gh pr: X Pull request o/r#12 can't be closed because it was already merged")
		}
		return run(ctx, env, args...)
	}
	if _, err := k.Trial(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
}

// The plan comes first: on GitHub Free the check stops there with what to do; a rehearsal warns
// and goes on.
func TestCheckPlanFirst(t *testing.T) {
	free := func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return nil, errors.New("gh api: Upgrade to GitHub Pro or make this repository public to enable this feature. (HTTP 403)")
	}
	k := &Kit{GH: free, Out: &bytes.Buffer{}}
	k.Config.Tracker.GitHub.Repositories = []string{"o/r", "o/s"}
	k.Config.Tracker.GitHub.WriteScope = &[]config.ScopeRule{{Repository: "o/r"}, {Repository: "o/s"}}
	rs := k.Check(context.Background(), nil)
	if len(rs) != 1 || rs[0].OK || !strings.Contains(rs[0].Detail, "upgrade to Pro first") || k.Report(rs) {
		t.Fatalf("%+v", rs)
	}
}

// The trial runs in the written repositories that are not public, or in the ones named (each a
// written one); refused when nothing is left.
func TestTrialRepos(t *testing.T) {
	scope := []config.ScopeRule{{Repository: "acme/shop"}, {Repository: "acme/lib"}, {Repository: "acme/shop", OnlyLabel: "x"}}
	var cfg config.Config
	cfg.Tracker.GitHub.WriteScope = &scope
	cfg.Tracker.GitHub.Public = []string{"acme/lib"}
	if got, err := TrialRepos(cfg, nil); err != nil || fmt.Sprint(got) != "[acme/shop]" {
		t.Fatalf("default: %v %v", got, err)
	}
	if got, err := TrialRepos(cfg, []string{"ACME/Lib", "acme/lib"}); err != nil || fmt.Sprint(got) != "[acme/lib]" {
		t.Fatalf("named: %v %v", got, err)
	}
	if _, err := TrialRepos(cfg, []string{"acme/other"}); err == nil || !strings.Contains(err.Error(), "not a repository the coordinator writes") {
		t.Fatalf("an unwritten repository: %v", err)
	}
	cfg.Tracker.GitHub.Public = []string{"acme/lib", "acme/shop"}
	if _, err := TrialRepos(cfg, nil); err == nil || !strings.Contains(err.Error(), "every written repository is public") {
		t.Fatalf("all public: %v", err)
	}
}
