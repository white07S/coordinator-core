package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/prflow"
)

// The example file loads, and every value comes from it.
func TestExampleConfigLoads(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tracker.GitHub.Repositories) == 0 || c.Tracker.GitHub.Board.ProjectID == "" ||
		c.Coordinator.Intake.Duplicates.Refuse == 0 || c.Tracker.GitHub.PollInterval.Duration != 45*time.Second ||
		c.Usage.Dir != "/var/lib/coordinator/usage" || c.Coordinator.Budget == nil ||
		c.Notifier.Alertmanager == nil || c.Notifier.Alertmanager.Routes["budget"] == "" {
		t.Fatalf("%+v", c)
	}
	// A review's model whatever the issue's size.
	rm := c.Coordinator.Dispatcher.ReviewModels
	if len(rm) != 2 || rm.Choose("claude", "", "S", "").Model != "sonnet" || rm.Choose("claude", "", "S", "").Effort != "high" {
		t.Errorf("review_models %+v", rm)
	}
	// The options the claims and intake use are on the board.
	b := c.Tracker.GitHub.Board
	for _, o := range []string{"Backlog", "Todo", "In Progress", "In Review", "Done"} {
		if _, err := b.Status.Option(o); err != nil {
			t.Error(err)
		}
	}
	if _, err := b.Project.Option(b.ProjectName); err != nil {
		t.Error(err)
	}
}

func write(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnknownFieldsAndMissingValuesAreRefused(t *testing.T) {
	if _, err := Load(write(t, `{"tracker": {"github": {"repos": ["a/b"]}}}`)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("a typo was accepted: %v", err)
	}
	_, err := Load(write(t, `{"tracker": {"github": {"repositories": ["nope"]}}}`))
	for _, want := range []string{"server.listen", "store.postgres.url_env", "tracker.github.token_env or token_file", "tracker.github.board", "not owner/name"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q in %v", want, err)
		}
	}
	if _, err := Load(write(t, `{"tracker": {"github": {"poll_interval": "soon"}}}`)); err == nil {
		t.Fatal("a bad duration was accepted")
	}
}

func TestSecretsAreReadFromWhereTheFileSays(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("  secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := Config{}
	c.Tracker.GitHub.TokenFile = tok
	c.Store.Postgres.URLEnv = "COORDINATOR_TEST_URL"
	t.Setenv("COORDINATOR_TEST_URL", "postgres://x")
	if got, err := c.GitHubToken(); err != nil || got != "secret" {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := c.DatabaseURL(); err != nil || got != "postgres://x" {
		t.Fatalf("%q %v", got, err)
	}
	t.Setenv("COORDINATOR_TEST_URL", "")
	if _, err := c.DatabaseURL(); err == nil {
		t.Fatal("an unset variable was accepted")
	}
}

// Durations may not be negative, the lease must be renewed well within its TTL, and duplicate
// thresholds come all three or not at all, in order.
func TestTimingsAndThresholdsAreChecked(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ from, to, want string }{
		"negative interval":       {`"interval": "45s", "settle"`, `"interval": "-1m", "settle"`, "coordinator.reconcile.interval must not be negative"},
		"negative poll":           {`"poll_interval": "45s"`, `"poll_interval": "-45s"`, "tracker.github.poll_interval must not be negative"},
		"renew too slow":          {`"renew": "5s"`, `"renew": "15s"`, "renew at most half of ttl"},
		"partial duplicates":      {`"duplicates": {"refuse": 0.85, "flag": 0.55, "floor": 0.25}`, `"duplicates": {"refuse": 0.9}`, "all three thresholds"},
		"thresholds out of order": {`"flag": 0.55`, `"flag": 0.9`, "all three thresholds"},
		"relative usage dir":      {`"dir": "/var/lib/coordinator/usage"`, `"dir": ".agent-usage"`, "usage.dir"},
		"negative usage poll":     {`"poll": "60s"`, `"poll": "-1s"`, "usage.poll must not be negative"},
		"budget out of order":     {`"routine": 65, "urgent": 95`, `"routine": 99, "urgent": 95`, "coordinator.budget: codex: 0 < routine ≤ urgent ≤ 100"},
		"budget odd window":       {`"windows": ["weekly"]`, `"windows": ["daily"]`, `window "daily" is not 5h or weekly`},
		"budget no staleness":     {`"stale_after": "20m",`, ``, "coordinator.budget: stale_after is required"},
		"budget without usage":    {`"usage": {"dir": "/var/lib/coordinator/usage", "poll": "60s"},`, ``, "coordinator.budget needs usage.dir"},
		"notifier without route":  {`"routes": {"budget": "limits", "auth": "logins", "dispatch": "workers", "digest": "daily"}`, `"routes": {"auth": "logins", "dispatch": "workers", "digest": "daily"}`, "notifier.alertmanager.routes.budget is required"},
		"digest without route":    {`, "digest": "daily"}`, `}`, "notifier.alertmanager.routes.digest is required"},
		"digest at no time":       {`"digest": {"at": "06:30"}`, `"digest": {"at": "6am"}`, "coordinator.digest.at (HH:MM, UTC) is required"},
		"auth without route":      {`"routes": {"budget": "limits", "auth": "logins", "dispatch": "workers", "digest": "daily"}`, `"routes": {"budget": "limits", "dispatch": "workers", "digest": "daily"}`, "notifier.alertmanager.routes.auth is required"},
		"auth without warning":    {`"warn_before": "120h", `, ``, "coordinator.auth.warn_before and stale_after is required"},
		"ceiling odd size":        {`"tokens": {"S": 4000000`, `"tokens": {"s": 4000000`, `size "s" is not one of S, M, L`},
		"ceiling hard below 1":    {`"hard": 1.5`, `"hard": 0.9`, "hard at least 1"},
		"model of another tool":   {`{"provider": "claude", "model": "opus"}`, `{"provider": "claude", "model": "gpt-6-astra"}`, `coordinator.dispatcher.models: rule 2: model "gpt-6-astra" is not a claude model`},
		"notifier without url":    {`"url_env": "NOTIFY_URL", `, ``, "notifier.alertmanager.url_env and service is required"},
	} {
		t.Run(name, func(t *testing.T) {
			s := string(base)
			if !strings.Contains(s, c.from) {
				t.Fatalf("setup: %q not in the example file", c.from)
			}
			_, err := Load(write(t, strings.Replace(s, c.from, c.to, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

// The write scope must be given (an empty list writes nowhere) and name watched repositories; a
// deployment id is required.
func TestWriteScopeAndDeploymentAreRequired(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Session(); got.Deployment != "main" || !strings.Contains(got.WriteScope, `{"repository":"acme/coordinator","only_label":"e2e-test"}`) ||
		!strings.Contains(got.WriteScope, `{"repository":"acme/shop"}`) {
		t.Fatalf("session %+v", got)
	}
	// The example file takes both lists from the repositories file; inline, they
	// are checked the same way.
	fileLine := `"repositories_file": "/etc/coordinator/github.json",`
	watched := `"repositories": ["o/a"],`
	for name, cc := range map[string]struct{ from, to, want string }{
		"no scope":      {fileLine, watched, "tracker.github.write_scope"},
		"unwatched":     {fileLine, watched + `"write_scope": [{"repository": "someone/else"}],`, "not a watched repository"},
		"both":          {fileLine, fileLine + watched, "not both"},
		"file missing":  {fileLine, `"repositories_file": "/nonexistent/github.json",`, "the deployment writes it"},
		"no deployment": {`"deployment": "main",`, ``, "coordinator.deployment"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "file missing" {
				t.Setenv(GitHubFileEnv, "") // the file it names, not the test copy
			}
			s := string(base)
			if cc.from == "" || !strings.Contains(s, cc.from) {
				t.Fatalf("setup: %q not in the example file", cc.from)
			}
			if _, err := Load(write(t, strings.Replace(s, cc.from, cc.to, 1))); err == nil || !strings.Contains(err.Error(), cc.want) {
				t.Fatalf("want %q, got %v", cc.want, err)
			}
		})
	}
}

// The server listens on loopback only.
func TestListenIsLoopback(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"0.0.0.0:8536", "myhost:8536", "198.51.100.5:8536", ":8536", "127.0.0.1", "127.0.0.1:80", "localhost:http"} {
		s := strings.Replace(string(base), `"listen": "127.0.0.1:8536"`, `"listen": "`+l+`"`, 1)
		if _, err := Load(write(t, s)); err == nil || !strings.Contains(err.Error(), "server.listen") {
			t.Errorf("listen %q accepted: %v", l, err)
		}
	}
	for _, l := range []string{"localhost:8536", "[::1]:8536"} {
		s := strings.Replace(string(base), `"listen": "127.0.0.1:8536"`, `"listen": "`+l+`"`, 1)
		if _, err := Load(write(t, s)); err != nil {
			t.Errorf("listen %q refused: %v", l, err)
		}
	}
}

// The status page's listener: loopback too, on a port of its own; off when empty; its
// hostnames are bare names.
func TestStatusListen(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	const was = `"status_listen": "127.0.0.1:8538", "status_hosts": ["status.example.com"]`
	if !strings.Contains(string(base), was) {
		t.Fatalf("the example file no longer has %s", was)
	}
	for _, c := range []struct {
		with, want string // want "": accepted
	}{
		{`"status_listen": ""`, ""},
		{`"status_listen": "[::1]:8538"`, ""},
		{`"status_listen": "127.0.0.1:8538", "status_hosts": ["a.example", "b.example"]`, ""},
		{`"status_listen": "0.0.0.0:8538"`, "server.status_listen"},
		{`"status_listen": "127.0.0.1:8536"`, "server.status_listen"},
		{`"status_listen": "127.0.0.1:80"`, "server.status_listen"},
		{`"status_listen": "", "status_hosts": ["a.example"]`, "status_hosts needs server.status_listen"},
		{`"status_listen": "127.0.0.1:8538", "status_hosts": ["https://a.example"]`, "server.status_hosts"},
		{`"status_listen": "127.0.0.1:8538", "status_hosts": ["a.example:443"]`, "server.status_hosts"},
		{`"status_listen": "127.0.0.1:8538", "status_hosts": ["A.example"]`, "server.status_hosts"},
	} {
		_, err := Load(write(t, strings.Replace(string(base), was, c.with, 1)))
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.with, err, c.want)
		}
	}
}

// The token: from the variable token_env names when it is set there, else from token_file; with
// only token_env and the variable unset, an error naming it.
func TestTokenFromEnvOrFile(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := Config{}
	c.Tracker.GitHub.TokenEnv, c.Tracker.GitHub.TokenFile = "COORDINATOR_TEST_TOKEN", tok
	t.Setenv("COORDINATOR_TEST_TOKEN", " from-env ")
	if got, _ := c.GitHubToken(); got != "from-env" {
		t.Fatalf("env set: %q", got)
	}
	t.Setenv("COORDINATOR_TEST_TOKEN", "")
	if got, _ := c.GitHubToken(); got != "from-file" {
		t.Fatalf("env unset: %q", got)
	}
	c.Tracker.GitHub.TokenFile = ""
	if _, err := c.GitHubToken(); err == nil || !strings.Contains(err.Error(), "COORDINATOR_TEST_TOKEN") {
		t.Fatalf("neither: %v", err)
	}
}

// The example budget: Claude 75%, Codex 65% for routine work, both 95% for urgent work; Claude
// on its 5-hour and weekly windows, Codex on its weekly one, Codex's own orchestration warned at 75% and stopped at 85%; readings older
// than 20 minutes are unknown.
func TestExampleBudget(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Coordinator.Budget.Policy()
	cl, cx := p.Providers["claude"], p.Providers["codex"]
	if p.StaleAfter != 20*time.Minute || cl.Routine != 75 || cl.Urgent != 95 || cx.Routine != 65 || cx.Urgent != 95 ||
		cx.OrchestrationWarn != 75 || cx.OrchestrationStop != 85 ||
		strings.Join(cl.Windows, ",") != "5h,weekly" || strings.Join(cx.Windows, ",") != "weekly" {
		t.Fatalf("%+v", p)
	}
}

// The notifier's URL comes from the variable the file names; a named variable that is unset is
// an error, no notifier is none.
func TestNotifyURL(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTIFY_URL", "")
	if _, err := c.NotifyURL(); err == nil {
		t.Fatal("an unset NOTIFY_URL was accepted")
	}
	t.Setenv("NOTIFY_URL", "http://127.0.0.1:9093/api/v2/alerts")
	if u, err := c.NotifyURL(); err != nil || u != "http://127.0.0.1:9093/api/v2/alerts" {
		t.Fatalf("%q %v", u, err)
	}
	c.Notifier.Alertmanager = nil
	if u, err := c.NotifyURL(); err != nil || u != "" {
		t.Fatalf("%q %v", u, err)
	}
}

// The example watches logins: five days' warning ahead of an expiry, checks older than 45 minutes unknown.
func TestExampleAuth(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.AuthPolicy(); p == nil || p.WarnBefore != 5*24*time.Hour || p.StaleAfter != 45*time.Minute {
		t.Fatalf("%+v", p)
	}
}

// The example ceilings: S 4M, M 8M, L 16M weighted tokens, 8M without a size, stopped 15 minutes
// after "wrap up" or at once at 150%.
func TestExampleCeiling(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	l := c.CeilingLimits()
	if l == nil || l.BySize["S"] != 4_000_000 || l.BySize["M"] != 8_000_000 || l.BySize["L"] != 16_000_000 ||
		l.Default != 8_000_000 || l.Grace != 15*time.Minute || l.Hard != 1.5 {
		t.Fatalf("%+v", l)
	}
}

// The example model policy: Claude bugs on sonnet at medium effort, other Claude work on opus;
// Codex its own default.
func TestExampleModels(t *testing.T) {
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Coordinator.Dispatcher.Models
	if got := p.Choose("claude", "feature", "L", ""); got.Model != "opus" || got.Effort != "" {
		t.Errorf("claude feature: %+v", got)
	}
	if got := p.Choose("claude", "bug", "S", ""); got.Model != "sonnet" || got.Effort != "medium" {
		t.Errorf("claude bug: %+v", got)
	}
	if got := p.Choose("codex", "bug", "S", ""); got.Model != "" || got.From != "policy" {
		t.Errorf("codex: %+v", got)
	}
}

// The repositories file's scope is read strictly, and its worker is required: a misspelled
// only_label must not widen the scope to the whole repository.
// Workers per repository from the repositories file: given ones as they are, a write repository
// without them 2 Claude and 2 Codex; the machine's cap is the example's; the old global concurrency is gone.
func TestRepoWorkersAndMachineCap(t *testing.T) {
	good, err := os.ReadFile("testdata/github.json")
	if err != nil {
		t.Fatal(err)
	}
	from := `"full_name": "acme/shop",`
	if !strings.Contains(string(good), from) {
		t.Fatal("setup: no shop in the test copy")
	}
	partial := `"full_name": "acme/coordinator",`
	if !strings.Contains(string(good), partial) {
		t.Fatal("setup: no coordinator in the test copy")
	}
	file := strings.Replace(string(good), from, from+` "workers": {"claude": 1, "codex": 0},`, 1)
	file = strings.Replace(file, partial, partial+` "workers": {"claude": 3},`, 1) // codex left out: the default
	t.Setenv(GitHubFileEnv, write(t, file))
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	got := c.Tracker.GitHub.RepoWorkers()
	if fmt.Sprint(got) != "map[acme/coordinator:map[claude:3 codex:2] acme/shop:map[claude:1 codex:0]]" {
		t.Fatalf("workers %v", got)
	}
	// Reviewers apart from workers: a repository with none gets 1 of each, the shop held at 0 workers too.
	if got := c.Tracker.GitHub.RepoReviewers(); fmt.Sprint(got) != "map[acme/coordinator:map[claude:1 codex:1] acme/shop:map[claude:1 codex:1]]" {
		t.Fatalf("reviewers %v", got)
	}
	file = strings.Replace(file, from, from+` "reviewers": {"codex": 0},`, 1)
	t.Setenv(GitHubFileEnv, write(t, file))
	if c, err = Load("testdata/coordinator.json"); err != nil {
		t.Fatal(err)
	}
	if got := c.Tracker.GitHub.RepoReviewers(); fmt.Sprint(got) != "map[acme/coordinator:map[claude:1 codex:1] acme/shop:map[claude:1 codex:0]]" {
		t.Fatalf("reviewers %v", got)
	}
	for _, bad := range []string{`"reviewers": {"codex": 9},`, `"reviewers": {"gemini": 1},`, `"reviewers": {"claude": -1},`} {
		t.Setenv(GitHubFileEnv, write(t, strings.Replace(file, partial, partial+" "+bad, 1)))
		if _, err := Load("testdata/coordinator.json"); err == nil || !strings.Contains(err.Error(), "tracker.github.reviewers.acme/coordinator") {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
	if c.Coordinator.Dispatcher.MaxSessions != 4 {
		t.Errorf("max_sessions %d", c.Coordinator.Dispatcher.MaxSessions)
	}
	example, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(example), `{"agent": "claude-worker"}`, `{"agent": "claude-worker", "concurrency": 1}`, 1)
	if _, err := Load(write(t, old)); err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("the old concurrency was accepted: %v", err)
	}
}

func TestRepositoriesFileIsStrict(t *testing.T) {
	good, err := os.ReadFile("testdata/github.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, cc := range map[string]struct{ from, to, want string }{
		"misspelled": {`"only_label": "e2e-test"`, `"only_lable": "e2e-test"`, "only_lable"},
		"no worker":  {`"worker": "acme-worker",`, ``, "`worker` are required"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(string(good), cc.from) {
				t.Fatalf("setup: %q not in the test copy", cc.from)
			}
			i := strings.LastIndex(string(good), cc.from) // in write_scope, the last part of the file
			t.Setenv(GitHubFileEnv, write(t, string(good[:i])+cc.to+string(good[i+len(cc.from):])))
			if _, err := Load("testdata/coordinator.json"); err == nil || !strings.Contains(err.Error(), cc.want) {
				t.Fatalf("want %q, got %v", cc.want, err)
			}
		})
	}
	c, err := Load("testdata/coordinator.json")
	if err != nil || c.Tracker.GitHub.Worker != "acme-worker" || len(c.Tracker.GitHub.Repositories) != 2 ||
		c.Tracker.GitHub.OwnerTokenExpires.Format("2006-01-02") != "2030-01-31" ||
		c.Tracker.GitHub.Board.Projects["acme/shop"] != "Shop" || c.Tracker.GitHub.Board.Projects["acme/coordinator"] != "Coordinator" {
		t.Fatalf("%v %+v", err, c.Tracker.GitHub)
	}
}

// A status theme names an absolute CSS file and data-* attributes only.
func TestStatusTheme(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	for theme, want := range map[string]string{
		`{"css": "/srv/theme.css", "attributes": {"data-theme": "midnight"}}`: "",
		`{"css": "theme.css"}`: "an absolute path",
		`{"css": "/srv/theme.css", "attributes": {"onload": "x"}}`: "not a data-* attribute",
		`{"css": "/srv/theme.css", "attributes": {"data-X": "x"}}`: "not a data-* attribute",
	} {
		s := strings.Replace(string(base), `"status_listen": `, `"status_theme": `+theme+`, "status_listen": `, 1)
		_, err := Load(write(t, s))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", theme, err, want)
		}
	}
}

// The examples in examples/ load as written: the coordinator's file with its repositories file,
// and the runner's.
func TestExamplesLoad(t *testing.T) {
	t.Setenv(GitHubFileEnv, "../examples/github.json")
	for _, f := range []string{"../examples/coordinator.json", "../examples/coordinator.full.json"} {
		if _, err := Load(f); err != nil {
			t.Fatal(f, err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	if _, err := LoadRunner("../examples/runner.json"); err != nil {
		t.Fatal(err)
	}
}

// A theme without the status page's listener is refused: it would be ignored.
func TestStatusThemeNeedsTheListener(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(base), `"status_listen": "127.0.0.1:8538", "status_hosts": ["status.example.com"]`,
		`"status_listen": "", "status_theme": {"css": "/srv/theme.css"}`, 1)
	if _, err := Load(write(t, s)); err == nil || !strings.Contains(err.Error(), "server.status_theme needs server.status_listen") {
		t.Fatalf("%v", err)
	}
}

// A repositories file marks public repositories and who commits there; a public repository needs
// that identity, and must be watched.
func TestPublicRepositories(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	file := func(body string) {
		t.Setenv(GitHubFileEnv, write(t, body))
	}
	const repos = `"repositories": {"shop": {"full_name": "acme/shop", "project": "Shop", "public": true},
		"coordinator": {"full_name": "acme/coordinator", "project": "Coordinator"}}`
	file(`{"watch": ["acme/coordinator", "acme/shop"], "write_scope": [{"repository": "acme/shop"}], "worker": "acme-bot",
		"public_identity": {"name": "acme", "email": "1+acme@users.noreply.github.com"}, ` + repos + `}`)
	c, err := Load(write(t, string(base)))
	if err != nil {
		t.Fatal(err)
	}
	g := c.Tracker.GitHub
	if !g.IsPublic("acme/shop") || !g.IsPublic("ACME/Shop") || g.IsPublic("acme/coordinator") ||
		g.PublicIdentity == nil || g.PublicIdentity.Name != "acme" {
		t.Fatalf("public %v identity %+v", g.Public, g.PublicIdentity)
	}
	file(`{"watch": ["acme/coordinator", "acme/shop"], "write_scope": [{"repository": "acme/shop"}], "worker": "acme-bot", ` + repos + `}`)
	if _, err := Load(write(t, string(base))); err == nil || !strings.Contains(err.Error(), "tracker.github.public_identity") {
		t.Fatalf("a public repository without an identity: %v", err)
	}
	file(`{"watch": ["acme/coordinator"], "write_scope": [], "worker": "acme-bot",
		"public_identity": {"name": "acme", "email": "1+acme@users.noreply.github.com"}, ` + repos + `}`)
	if _, err := Load(write(t, string(base))); err == nil || !strings.Contains(err.Error(), "acme/shop is not a watched repository") {
		t.Fatalf("an unwatched public repository: %v", err)
	}
	file(`{"watch": ["acme/coordinator"], "write_scope": [], "worker": "acme-bot",
		"public_identity": {"name": "acme", "email": "1+acme@users.noreply.github.com"},
		"repositories": {"shop": {"project": "Shop", "public": true}}}`)
	if _, err := Load(write(t, string(base))); err == nil || !strings.Contains(err.Error(), "marked public has no full_name") {
		t.Fatalf("a public entry without a name: %v", err)
	}
}

// Public repositories given inline: checked the same way, and never together with a file.
func TestPublicRepositoriesInline(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	gh := doc["tracker"].(map[string]any)["github"].(map[string]any)
	delete(gh, "repositories_file")
	gh["repositories"], gh["write_scope"] = []string{"acme/shop"}, []any{}
	repo := "acme/shop"
	load := func(public []string, id any) error {
		gh["public"], gh["public_identity"] = public, id
		b, _ := json.Marshal(doc)
		_, err := Load(write(t, string(b)))
		return err
	}
	if err := load([]string{repo}, map[string]string{"name": "acme", "email": "1+acme@users.noreply.github.com"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []any{nil, map[string]string{"name": "acme", "email": "not an address"},
		map[string]string{"name": "a <b>", "email": "a@example.com"}, map[string]string{"name": "", "email": "a@example.com"}} {
		if err := load([]string{repo}, id); err == nil || !strings.Contains(err.Error(), "public_identity") {
			t.Errorf("identity %v: %v", id, err)
		}
	}
	gh["repositories_file"] = write(t, `{"watch": [], "write_scope": [], "worker": "x", "repositories": {}}`)
	if err := load([]string{repo}, map[string]string{"name": "acme", "email": "a@example.com"}); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("a file and inline public: %v", err)
	}
}

// public_owner_label must be an owner label.
func TestPublicOwnerLabel(t *testing.T) {
	base, err := os.ReadFile("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	gh := doc["tracker"].(map[string]any)["github"].(map[string]any)
	for label, ok := range map[string]bool{"owner:bot": true, "bot": false, "owner:": false, "owner:a,b": false} {
		gh["public_owner_label"] = label
		b, _ := json.Marshal(doc)
		_, err := Load(write(t, string(b)))
		if ok != (err == nil) || (!ok && !strings.Contains(err.Error(), "public_owner_label")) {
			t.Errorf("%q: %v", label, err)
		}
	}
}

// No worker agent may have the public owner label as its own.
func TestPublicOwnerLabelIsNoAgents(t *testing.T) {
	base, err := os.ReadFile("../examples/coordinator.full.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	workers := doc["coordinator"].(map[string]any)["dispatcher"].(map[string]any)["workers"].(map[string]any)
	for _, w := range workers {
		w.(map[string]any)["agent"] = "agent"
		break
	}
	b, _ := json.Marshal(doc)
	if _, err := Load(write(t, string(b))); err == nil || !strings.Contains(err.Error(), `tracker.github.public_owner_label "owner:agent" is the own label of`) {
		t.Fatalf("an agent named agent: %v", err)
	}
	// Without workers, /assign's agents are named after the providers.
	base, _ = os.ReadFile("testdata/coordinator.json")
	doc = map[string]any{}
	_ = json.Unmarshal(base, &doc)
	delete(doc["coordinator"].(map[string]any)["dispatcher"].(map[string]any), "workers")
	doc["tracker"].(map[string]any)["github"].(map[string]any)["public_owner_label"] = "owner:claude"
	b, _ = json.Marshal(doc)
	if _, err := Load(write(t, string(b))); err == nil || !strings.Contains(err.Error(), `is the own label of claude's agent "claude"`) {
		t.Fatalf("the label of /assign claude: %v", err)
	}
}

// A repository's land policy: off by default, an unknown value refused, and a fast-forward needs
// the identity its commits must carry.
func TestLandPolicy(t *testing.T) {
	const identity = `{"name": "acme", "email": "1+acme@users.noreply.github.com"}`
	for entry, want := range map[string]struct {
		rule      prflow.Rule
		mergeBase bool
		err       string
	}{
		``:                                     {},
		`, "merge_base": true`:                 {mergeBase: true},
		`, "land": "off", "merge_base": false`: {},
		`, "merge_base": "yes"`:                {err: "cannot unmarshal"},
		`, "land": "off"`:                      {},
		`, "land": "merge"`:                    {rule: prflow.Rule{Method: "merge"}},
		`, "land": "fast-forward", "identity": ` + identity: {rule: prflow.Rule{Method: "fast-forward", Name: "acme", Email: "1+acme@users.noreply.github.com"}},
		`, "land": "fast-forward", "public": true`:          {rule: prflow.Rule{Method: "fast-forward", Name: "pub", Email: "pub@example.com"}},
		`, "land": "fast-forward"`:                          {err: "needs an identity"},
		`, "land": "squash"`:                                {err: `land "squash" is not off, merge or fast-forward`},
		`, "land": true`:                                    {err: "cannot unmarshal"},
	} {
		t.Setenv(GitHubFileEnv, write(t, `{"watch": ["acme/shop"], "write_scope": [], "worker": "acme-bot",
			"public_identity": {"name": "pub", "email": "pub@example.com"},
			"repositories": {"shop": {"full_name": "acme/shop"`+entry+`}}}`))
		c, err := Load("testdata/coordinator.json")
		if want.err != "" {
			if err == nil || !strings.Contains(err.Error(), want.err) {
				t.Errorf("%s: want %q, got %v", entry, want.err, err)
			}
		} else if gh := c.Tracker.GitHub; err != nil || gh.Land["acme/shop"] != want.rule || gh.MergeBase["acme/shop"] != want.mergeBase {
			t.Errorf("%s: %v land %+v, merge_base %+v", entry, err, gh.Land, gh.MergeBase)
		}
	}
}

// What is not landed is told in a notice, so landing needs somewhere to send it.
func TestLandNeedsNotifier(t *testing.T) {
	t.Setenv(GitHubFileEnv, write(t, `{"watch": ["acme/shop"], "write_scope": [], "worker": "acme-bot",
		"repositories": {"shop": {"full_name": "acme/shop", "land": "merge"}}}`))
	c, err := Load("testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Notifier.Alertmanager = nil
	if err := c.check(); err == nil || !strings.Contains(err.Error(), "what is not landed is told in a notice") {
		t.Fatalf("landing without a notifier: %v", err)
	}
}

func TestRepositoryWeights(t *testing.T) {
	good, err := os.ReadFile("testdata/github.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "2", "0", "-1", "1.5", `"2"`, "null"} {
		t.Run("weight="+value, func(t *testing.T) {
			file := string(good)
			if value != "" {
				file = strings.Replace(file, `"full_name": "acme/shop",`, `"full_name": "acme/shop", "weight": `+value+`,`, 1)
			}
			t.Setenv(GitHubFileEnv, write(t, file))
			c, err := Load("testdata/coordinator.json")
			if value != "" && value != "2" {
				if err == nil || !strings.Contains(err.Error(), "weight") {
					t.Fatalf("invalid weight: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if value == "2" && c.Tracker.GitHub.Weights["acme/shop"] != 2 {
				t.Fatalf("weights %v", c.Tracker.GitHub.Weights)
			}
			if value == "" && len(c.Tracker.GitHub.Weights) != 0 {
				t.Fatalf("omitted weights should use the default: %v", c.Tracker.GitHub.Weights)
			}
		})
	}
}
