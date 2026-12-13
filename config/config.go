// Package config is the coordinator's one configuration file, organised by component (the
// DESIGN "Extension points"): tracker.github, store.postgres, and
// later notifier.alertmanager, usage, runners.claude, runners.codex, each added when its component
// is built. Every deployment-specific value (repositories, board ids, owner, paths, routes) lives here,
// never in code. Secrets are not in the file: it names where to find them (an environment
// variable, a file).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/ceiling"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/models"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/store"
)

// Config is the whole file.
type Config struct {
	Server      Server      `json:"server"`
	Store       Store       `json:"store"`
	Tracker     Tracker     `json:"tracker"`
	Coordinator Coordinator `json:"coordinator"`
	Usage       Usage       `json:"usage"`
	Notifier    Notifier    `json:"notifier"`
}

// Notifier is where the coordinator's notices go: a notifier on this machine.
type Notifier struct {
	Alertmanager *struct {
		URLEnv  string `json:"url_env"` // the variable holding its /api/v2/alerts URL
		Service string `json:"service"` // the label service
		// Routes names the notifier's route for each kind of notice: budget, auth, dispatch.
		Routes map[string]string `json:"routes"`
	} `json:"alertmanager"`
}

// NotifyURL reads the notifier's URL from the variable the file names; "" without a notifier.
func (c Config) NotifyURL() (string, error) {
	a := c.Notifier.Alertmanager
	if a == nil {
		return "", nil
	}
	u := os.Getenv(a.URLEnv)
	if u == "" {
		return "", fmt.Errorf("notifier.alertmanager.url_env: %s is not set", a.URLEnv)
	}
	return u, nil
}

// Budget is the providers' limits (DESIGN §8), in percent of each window.
type Budget struct {
	StaleAfter Duration `json:"stale_after"` // a reading older than this is unknown
	Providers  map[string]struct {
		Windows          []string `json:"windows"` // the windows that must be known
		Routine          float64  `json:"routine"`
		Urgent           float64  `json:"urgent"`
		WarnUnknownAfter Duration `json:"warn_unknown_after"` // no reading for this long: a notice
		Orchestration    *struct {
			Warn float64 `json:"warn"`
			Stop float64 `json:"stop"`
		} `json:"orchestration,omitempty"`
	} `json:"providers"`
}

// Policy is the budget as the gate reads it.
func (b Budget) Policy() budget.Policy {
	p := budget.Policy{StaleAfter: b.StaleAfter.Duration, Providers: map[string]budget.Limits{}}
	for name, l := range b.Providers {
		lim := budget.Limits{Windows: l.Windows, Routine: l.Routine, Urgent: l.Urgent, WarnUnknownAfter: l.WarnUnknownAfter.Duration}
		if l.Orchestration != nil {
			lim.OrchestrationWarn, lim.OrchestrationStop = l.Orchestration.Warn, l.Orchestration.Stop
		}
		p.Providers[name] = lim
	}
	return p
}

// Usage is where the providers' plan usage is read from: the folder the owner's user
// writes on the runner's machine (the contract in docs/DESIGN.md §8), and how often. No folder: no readings, so the budget
// treats every window as unknown.
type Usage struct {
	Dir  string   `json:"dir"`
	Poll Duration `json:"poll"` // default one minute
}

// Server is where agents reach the MCP endpoint.
type Server struct {
	Listen string `json:"listen"` // e.g. 127.0.0.1:8536
	// StatusListen is the status page's own listener, e.g. 127.0.0.1:8538; "" is off. It
	// serves only the page and GET /api/status, never MCP or the runner's API.
	StatusListen string `json:"status_listen"`
	// StatusHosts are the hostnames the status listener answers besides loopback: the front
	// door's name for it.
	StatusHosts []string `json:"status_hosts"`
	// StatusTheme restyles the status page without rebuilding it; nil is the page's own look.
	StatusTheme *StatusTheme `json:"status_theme"`
}

// StatusTheme is a deployment's look for the status page: CSS loaded after the page's own (it
// redefines the design tokens, the variables in the page's tokens.css), and data-* attributes set
// on <html> for its selectors (e.g. {"data-theme": "midnight"}).
type StatusTheme struct {
	CSS        string            `json:"css"` // an absolute path, read once at start
	Attributes map[string]string `json:"attributes"`
}

// Store is the database.
type Store struct {
	Postgres struct {
		// URLEnv names the environment variable holding the connection URL (never the URL).
		URLEnv string `json:"url_env"`
		// Schema holds this deployment's tables (default public). Never the test suite's.
		Schema string `json:"schema"`
	} `json:"postgres"`
}

// Tracker is where the work is tracked.
type Tracker struct {
	GitHub GitHub `json:"github"`
}

// GitHub is the tracker on GitHub: the API, the token, the watched repositories and the board.
type GitHub struct {
	APIURL string `json:"api_url"` // default https://api.github.com
	// The coordinator's token, never printed: from the environment variable TokenEnv names when
	// it is set there (a service's settings), else from TokenFile.
	TokenEnv  string `json:"token_env"`
	TokenFile string `json:"token_file"`
	// RepositoriesFile is the repositories file (a JSON file of the deployment), from which Load takes
	// Repositories (its `watch`) and WriteScope (its `write_scope`): which repositories the
	// coordinator watches and writes is decided there, in a reviewed pull request. In a test
	// binary only, the environment's COORDINATOR_GITHUB_FILE names another (a copy in its
	// shape): a stray variable never changes the scope of a running coordinator. Either this or
	// both lists below, never both.
	RepositoriesFile string `json:"repositories_file,omitempty"`
	// Worker is the machine user's login, from the repositories file (empty without one).
	Worker string `json:"-"`
	// OwnerTokenExpires is when the owner's token that manages the repositories expires, from the
	// repositories file (zero: not declared); the dispatcher warns ahead of it.
	OwnerTokenExpires time.Time `json:"-"`
	Repositories      []string  `json:"repositories,omitempty"`
	// WriteScope is where the coordinator may write (DESIGN §3, write scope): repositories not
	// listed are only observed, their writes held and recorded. Required, even if empty.
	WriteScope *[]ScopeRule `json:"write_scope,omitempty"`
	// Workers is how many worker sessions of each provider run at once in a repository it writes:
	// the repositories file's `workers` (or given here with no file). A write
	// repository with none gets DefaultWorkers.
	Workers map[string]map[string]int `json:"workers,omitempty"`
	// Weights sets each repository's relative share of machine places; omitted entries use 1.
	Weights map[string]int `json:"weights,omitempty"`
	// Reviewers is how many review sessions (reviews and arbitrations) of each provider run at
	// once in a repository it writes, apart from its workers: the repositories file's
	// `reviewers` (or given here with no file). A write repository with none gets
	// DefaultReviewers; 0 stops its reviews.
	Reviewers map[string]map[string]int `json:"reviewers,omitempty"`
	// Public are the repositories whose everything (issues, pull requests, reviews, commits) is
	// public: their sessions are told so, and commit as PublicIdentity. From the repositories
	// file's `public` (or given here with no file).
	Public []string `json:"public,omitempty"`
	// PublicIdentity is who commits in a public repository (a name and an address, e.g. a
	// GitHub noreply address); required with Public. From the repositories file's
	// `public_identity` (or given here with no file).
	PublicIdentity *Identity `json:"public_identity,omitempty"`
	// Land is how each repository's worker pull requests are landed once the merge gate passes:
	// the repositories file's `land` and `identity` per repository (none without a file).
	Land map[string]prflow.Rule `json:"-"`
	// MergeBase opts repositories into updating reviewed heads independently of landing.
	MergeBase map[string]bool `json:"-"`
	// PublicOwnerLabel is the owner label a claim puts on its issue in a public repository, in
	// place of `owner:<agent>`, which would name the agent; default "owner:agent".
	PublicOwnerLabel string    `json:"public_owner_label,omitempty"`
	PollInterval     Duration  `json:"poll_interval"`
	Board            board.IDs `json:"board"`
}

// Identity is a git author: a name and an email address.
type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// validIdentity: a name and an address git accepts as an ident (no angle brackets or line breaks;
// the address is local@domain without spaces).
func validIdentity(id Identity) bool {
	bad := func(s string) bool { return strings.ContainsAny(s, "<>\n\r") }
	local, domain, ok := strings.Cut(id.Email, "@")
	return strings.TrimSpace(id.Name) != "" && !bad(id.Name) && !bad(id.Email) && ok && local != "" && domain != "" &&
		!strings.ContainsAny(id.Email, " \t")
}

// IsPublic says whether a repository is public (Public).
func (g GitHub) IsPublic(repo string) bool {
	return slices.ContainsFunc(g.Public, func(r string) bool { return strings.EqualFold(r, repo) })
}

// ScopeRule lets the coordinator write to a repository; with OnlyLabel, only to the issues it
// created, the issues carrying that label, and the pull requests of claims on them.
type ScopeRule struct {
	Repository string `json:"repository"`
	OnlyLabel  string `json:"only_label,omitempty"`
}

// Coordinator holds the timings and thresholds of the coordinator's own parts. A duration left
// out (or "0s") takes the part's default; a negative one is refused.
type Coordinator struct {
	// Deployment names this running coordinator (e.g. "main"): its outbox rows carry it, and it
	// delivers no other deployment's rows.
	Deployment string `json:"deployment"`
	Leader     struct {
		Name  string   `json:"name"`
		TTL   Duration `json:"ttl"`
		Renew Duration `json:"renew"`
	} `json:"leader"`
	Claims struct {
		Lease Duration `json:"lease"`
		Grace Duration `json:"grace"`
	} `json:"claims"`
	Intake struct {
		Wait           Duration          `json:"wait"`
		BlockerTimeout Duration          `json:"blocker_timeout"`
		Duplicates     intake.Duplicates `json:"duplicates"`
		// ReadyAgents may pass submit_task's ready, the owner's approval for Todo: the
		// identities of the maintainers who approve. Empty: nobody.
		ReadyAgents []string `json:"ready_agents"`
	} `json:"intake"`
	Reconcile struct {
		Interval Duration `json:"interval"`
		Settle   Duration `json:"settle"`
		Lookback Duration `json:"lookback"`
	} `json:"reconcile"`
	Sweeps struct {
		Interval Duration `json:"interval"`
	} `json:"sweeps"`
	Release struct {
		Interval   Duration `json:"interval"`
		StallAfter Duration `json:"stall_after"`
	} `json:"release"`
	// Budget, when given, gates claim_next; without it nothing is held back.
	Budget *Budget `json:"budget"`
	// Auth, when given, watches the providers' logins: notices, and with a budget no new
	// work for a provider whose login failed.
	Auth *struct {
		WarnBefore Duration `json:"warn_before"` // announce an expiry this long ahead
		StaleAfter Duration `json:"stale_after"` // a check older than this is unknown
	} `json:"auth"`
	// Dispatcher is how the coordinator starts worker sessions (DESIGN §9).
	Dispatcher Dispatcher `json:"dispatcher"`
	// Digest, when given, sends the owner a daily summary from At (UTC, "HH:MM") on, by the
	// notifier's route `digest`.
	Digest *struct {
		At string `json:"at"`
	} `json:"digest"`
	// Ceiling, when given, stops a runaway session: token ceilings by the issue's size.
	Ceiling *struct {
		Tokens  map[string]int64 `json:"tokens"`  // by Size: S, M, L
		Default int64            `json:"default"` // an issue without a size
		Grace   Duration         `json:"grace"`   // from "wrap up" to the stop
		Hard    float64          `json:"hard"`    // stop at once at this multiple of the ceiling
	} `json:"ceiling"`
	// RefactorSweep is the weekly refactor sweep, `coordinator refactor-sweep` on the runner's machine (its
	// timer of the deployment): off unless enabled; at most PerWeek issues per repository in seven
	// days (default 3); a function over MaxLines lines is a finding (default 80).
	RefactorSweep struct {
		Enabled  bool `json:"enabled"`
		PerWeek  int  `json:"per_week"`
		MaxLines int  `json:"max_lines"`
	} `json:"refactor_sweep"`
}

// DigestAt is the time of day (UTC) the digest is due from; ok is false without a digest.
func (c Config) DigestAt() (time.Duration, bool) {
	d := c.Coordinator.Digest
	if d == nil {
		return 0, false
	}
	t, err := time.Parse("15:04", d.At)
	if err != nil {
		return 0, false
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, true
}

// CeilingLimits is the ceiling's limits, nil without coordinator.ceiling.
func (c Config) CeilingLimits() *ceiling.Limits {
	x := c.Coordinator.Ceiling
	if x == nil {
		return nil
	}
	return &ceiling.Limits{BySize: x.Tokens, Default: x.Default, Grace: x.Grace.Duration, Hard: x.Hard}
}

// DefaultWorkers is a write repository's sessions at once when the repositories file names none.
var DefaultWorkers = map[string]int{"claude": 2, "codex": 2}

// DefaultReviewers is a write repository's review sessions at once when the repositories file
// names none.
var DefaultReviewers = map[string]int{"claude": 1, "codex": 1}

// RepoWorkers is each write repository's worker sessions at once by provider.
func (g GitHub) RepoWorkers() map[string]map[string]int {
	return g.perRepo(DefaultWorkers, g.Workers)
}

// RepoReviewers is each write repository's review sessions at once by provider.
func (g GitHub) RepoReviewers() map[string]map[string]int {
	return g.perRepo(DefaultReviewers, g.Reviewers)
}

func (g GitHub) perRepo(def map[string]int, given map[string]map[string]int) map[string]map[string]int {
	out := map[string]map[string]int{}
	if g.WriteScope == nil {
		return out
	}
	for _, r := range *g.WriteScope {
		// A provider the file leaves out gets the default, not none (0 is said explicitly).
		w := maps.Clone(def)
		maps.Copy(w, given[r.Repository])
		out[r.Repository] = w
	}
	return out
}

// Dispatcher is the coordinator's half of the dispatcher: whether it starts sessions, the
// runner's agent (the only token its API takes), each provider's worker agent, the machine's
// cap on sessions (per repository: tracker.github's workers), the model policy, and its timings.
// Rules are the deployment's rules named in the sessions' prompts, as the sessions read them (a path may
// start with "~/": the session's home).
type Rules struct {
	Work   string   `json:"work"`
	Review []string `json:"review"`
	// Public is named, besides the others, to sessions in a public repository: how to write
	// what everyone can read.
	Public string `json:"public"`
}

type Dispatcher struct {
	// Enabled: start and end worker sessions. Off, the runner's API still answers (it hands out
	// nothing new) and sessions already running are still watched.
	Enabled bool                        `json:"enabled"`
	Runner  string                      `json:"runner"`
	Workers map[string]DispatcherWorker `json:"workers"`
	// MaxSessions is the machine's capacity: dispatcher sessions at once in all, reviewers included,
	// whatever the repositories allow (Rust builds side by side), not a budget. 0: 6.
	MaxSessions int `json:"max_sessions"`
	// Models is the model policy: provider × type × size → model and effort, read top to
	// bottom; an issue's own Model field wins. Empty: every tool's own default.
	Models models.Policy `json:"models"`
	// ReviewModels is what independent reviews and arbitrations run on, whatever the
	// issue's size or type: one rule per provider. Empty: the work's policy (Models).
	ReviewModels models.Policy `json:"review_models"`
	// Rules are the rules the sessions work by, besides the repository's own AGENTS.md: Work is
	// named in a worker's prompt (a file, with the part that applies), Review in a reviewer's and
	// an arbiter's RULES. Empty: AGENTS.md only.
	Rules      Rules    `json:"rules"`
	Interval   Duration `json:"interval"`    // default 30s
	IdleNotice Duration `json:"idle_notice"` // default 30m
	EndAfter   Duration `json:"end_after"`   // PR open and idle this long: ended (default 5m)
}

// AssignAgents is the agent /assign gives an issue to, by provider: the provider's dispatcher
// worker, or the agent named after the provider where there is none.
func (d Dispatcher) AssignAgents() map[string]string {
	agents := map[string]string{"claude": "claude", "codex": "codex"}
	for provider, w := range d.Workers {
		agents[provider] = w.Agent
	}
	return agents
}

// DispatcherWorker is one provider's worker agent.
type DispatcherWorker struct {
	Agent string `json:"agent"`
}

// AuthPolicy is the logins' policy, nil without coordinator.auth.
func (c Config) AuthPolicy() *auth.Policy {
	a := c.Coordinator.Auth
	if a == nil {
		return nil
	}
	return &auth.Policy{WarnBefore: a.WarnBefore.Duration, StaleAfter: a.StaleAfter.Duration}
}

// Duration is a time.Duration written as "45s", "2h" in the file.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string like \"45s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Load reads and checks the file. Unknown fields are refused, so a typo is not silently ignored.
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := c.Tracker.GitHub.loadRepositories(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := c.check(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// GitHubFileEnv names, when set in a test binary, the repositories file to read instead of
// repositories_file.
const GitHubFileEnv = "COORDINATOR_GITHUB_FILE"

// loadRepositories fills Repositories, WriteScope, Worker, OwnerTokenExpires and Board.Projects
// from RepositoriesFile.
func (g *GitHub) loadRepositories() error {
	if g.RepositoriesFile == "" {
		return nil
	}
	if g.Repositories != nil || g.WriteScope != nil || g.Public != nil || g.PublicIdentity != nil {
		return errors.New("tracker.github: repositories_file, or repositories, write_scope, public and public_identity, not both")
	}
	path := g.RepositoriesFile
	if p := os.Getenv(GitHubFileEnv); p != "" && testing.Testing() {
		path = p
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("tracker.github.repositories_file: %w (the deployment writes it; the coordinator's service must be allowed to read it)", err)
	}
	var f struct {
		Watch      []string        `json:"watch"`
		WriteScope json.RawMessage `json:"write_scope"`
		Worker     string          `json:"worker"`
		OwnerToken string          `json:"owner_token_expires"`
		Identity   *Identity       `json:"public_identity"`
		Repos      map[string]struct {
			FullName  string          `json:"full_name"`
			Project   string          `json:"project"`
			Workers   map[string]int  `json:"workers"`
			Reviewers map[string]int  `json:"reviewers"`
			Weight    json.RawMessage `json:"weight"`
			Public    bool            `json:"public"`
			Land      string          `json:"land"`
			MergeBase *bool           `json:"merge_base"`
			Identity  *Identity       `json:"identity"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return fmt.Errorf("tracker.github.repositories_file %s: %w", path, err)
	}
	// The scope's entries strictly: a misspelled only_label must not widen it to the whole
	// repository. (The rest of the file has more than this reads.)
	var scope []ScopeRule
	dec := json.NewDecoder(bytes.NewReader(f.WriteScope))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&scope); err != nil || f.Watch == nil || scope == nil || f.Worker == "" {
		return fmt.Errorf("tracker.github.repositories_file %s: `watch`, `write_scope` (repository, only_label) and `worker` are required %v", path, errOrNil(err))
	}
	if f.OwnerToken != "" {
		t, err := time.Parse("2006-01-02", f.OwnerToken)
		if err != nil {
			return fmt.Errorf("tracker.github.repositories_file %s: owner_token_expires: %w", path, err)
		}
		g.OwnerTokenExpires = t
	}
	g.Board.Projects = map[string]string{}
	for _, r := range f.Repos {
		if r.FullName != "" && r.Project != "" {
			g.Board.Projects[r.FullName] = r.Project
		}
		if len(r.Weight) != 0 {
			var weight int
			if err := json.Unmarshal(r.Weight, &weight); err != nil || r.FullName == "" || weight <= 0 {
				return fmt.Errorf("tracker.github.repositories_file: repositories.%s.weight must be a positive integer with a full_name", r.FullName)
			}
			if g.Weights == nil {
				g.Weights = map[string]int{}
			}
			g.Weights[r.FullName] = weight
		}
		if r.Public {
			if r.FullName == "" {
				return fmt.Errorf("tracker.github.repositories_file %s: a repository marked public has no full_name", path)
			}
			g.Public = append(g.Public, r.FullName)
		}
		if r.FullName != "" && r.Workers != nil {
			if g.Workers == nil {
				g.Workers = map[string]map[string]int{}
			}
			g.Workers[r.FullName] = r.Workers
		}
		if r.FullName != "" && r.Reviewers != nil {
			if g.Reviewers == nil {
				g.Reviewers = map[string]map[string]int{}
			}
			g.Reviewers[r.FullName] = r.Reviewers
		}
	}
	slices.Sort(g.Public)
	if f.Identity != nil && f.Identity.Name != "" {
		g.PublicIdentity = f.Identity
	}
	for key, r := range f.Repos {
		bad := func(why string) error {
			return fmt.Errorf("tracker.github.repositories_file %s: repositories.%s: %s", path, key, why)
		}
		landing := r.Land != "" && r.Land != prflow.LandOff
		if r.MergeBase == nil && !landing {
			continue
		}
		if !slices.ContainsFunc(f.Watch, func(w string) bool { return strings.EqualFold(w, r.FullName) }) {
			return bad("land or merge_base needs the full_name of a watched repository")
		}
		name := strings.ToLower(r.FullName)
		if r.MergeBase != nil {
			if _, twice := g.MergeBase[name]; twice {
				return bad("merge_base is set twice for " + r.FullName)
			}
			if g.MergeBase == nil {
				g.MergeBase = map[string]bool{}
			}
			g.MergeBase[name] = *r.MergeBase
		}
		if !landing {
			continue
		}
		if r.Land != prflow.LandMerge && r.Land != prflow.LandFastForward {
			return bad(fmt.Sprintf("land %q is not off, merge or fast-forward", r.Land))
		}
		if _, twice := g.Land[name]; twice {
			return bad("land is set twice for " + r.FullName)
		}
		rule := prflow.Rule{Method: r.Land}
		if r.Land == prflow.LandFastForward {
			id := r.Identity
			if id == nil && r.Public {
				id = g.PublicIdentity
			}
			if id == nil || !validIdentity(*id) {
				return bad("land fast-forward needs an identity (a name and an email address; a public repository may use public_identity)")
			}
			rule.Name, rule.Email = id.Name, id.Email
		}
		if g.Land == nil {
			g.Land = map[string]prflow.Rule{}
		}
		g.Land[name] = rule
	}
	g.Repositories, g.WriteScope, g.Worker = f.Watch, &scope, f.Worker
	return nil
}

func errOrNil(err error) string {
	if err == nil {
		return ""
	}
	return "(" + err.Error() + ")"
}

func (c Config) check() error {
	var errs []error
	need := func(ok bool, what string) {
		if !ok {
			errs = append(errs, errors.New(what+" is required"))
		}
	}
	for repo, weight := range c.Tracker.GitHub.Weights {
		if weight <= 0 {
			errs = append(errs, fmt.Errorf("tracker.github.weights.%s: must be a positive integer", repo))
		}
	}
	need(c.Server.Listen != "", "server.listen")
	if c.Server.Listen != "" {
		// Loopback only: agents on this machine reach it; nothing else may.
		host, port, err := net.SplitHostPort(c.Server.Listen)
		n, perr := strconv.Atoi(port)
		if err != nil || perr != nil || n <= 0 || n > 65535 || n == 80 || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			errs = append(errs, fmt.Errorf("server.listen %q: must be 127.0.0.1, localhost or [::1] with a port number other than 80", c.Server.Listen))
		}
	}
	if l := c.Server.StatusListen; l != "" {
		// Loopback too: the front door reaches it on this machine (its HAProxy, by status_hosts).
		host, port, err := net.SplitHostPort(l)
		n, perr := strconv.Atoi(port)
		_, mainPort, _ := net.SplitHostPort(c.Server.Listen)
		if err != nil || perr != nil || n <= 0 || n > 65535 || n == 80 || port == mainPort || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			errs = append(errs, fmt.Errorf("server.status_listen %q: must be 127.0.0.1, localhost or [::1] with a port other than 80 and server.listen's", l))
		}
	}
	for _, h := range c.Server.StatusHosts {
		if h == "" || strings.ContainsAny(h, ":/ ") || h != strings.ToLower(h) {
			errs = append(errs, fmt.Errorf("server.status_hosts: %q must be a lower-case hostname, without scheme or port", h))
		}
	}
	if len(c.Server.StatusHosts) > 0 && c.Server.StatusListen == "" {
		errs = append(errs, errors.New("server.status_hosts needs server.status_listen"))
	}
	if t := c.Server.StatusTheme; t != nil {
		if c.Server.StatusListen == "" {
			errs = append(errs, errors.New("server.status_theme needs server.status_listen"))
		}
		if !filepath.IsAbs(t.CSS) {
			errs = append(errs, fmt.Errorf("server.status_theme.css %q: an absolute path is required", t.CSS))
		}
		for name := range t.Attributes {
			if !themeAttribute.MatchString(name) {
				errs = append(errs, fmt.Errorf("server.status_theme.attributes: %q is not a data-* attribute name", name))
			}
		}
	}
	need(c.Store.Postgres.URLEnv != "", "store.postgres.url_env")
	if d := c.Coordinator.Digest; d != nil {
		_, ok := c.DigestAt()
		need(ok, "coordinator.digest.at (HH:MM, UTC)")
		need(c.Notifier.Alertmanager != nil, "notifier.alertmanager (the digest is a notice)")
	}
	need(c.Tracker.GitHub.TokenFile != "" || c.Tracker.GitHub.TokenEnv != "", "tracker.github.token_env or token_file")
	need(len(c.Tracker.GitHub.Repositories) > 0, "tracker.github.repositories")
	if l := c.Tracker.GitHub.PublicOwnerLabel; l != "" {
		need(strings.HasPrefix(l, "owner:") && len(l) > len("owner:") && len(l) <= 50 && !strings.ContainsAny(l, ",\n"),
			"tracker.github.public_owner_label (a label starting with \"owner:\", at most 50 characters)")
	}
	// The neutral label names no agent: no agent /assign or the dispatcher gives work to may have
	// it as its own (it would read as nobody's).
	neutral := c.Tracker.GitHub.PublicOwnerLabel
	if neutral == "" {
		neutral = "owner:agent"
	}
	for p, agent := range c.Coordinator.Dispatcher.AssignAgents() {
		if "owner:"+agent == neutral {
			errs = append(errs, fmt.Errorf("tracker.github.public_owner_label %q is the own label of %s's agent %q; "+
				"choose another, or rename the agent (coordinator.dispatcher.workers.%s.agent)", neutral, p, agent, p))
		}
	}
	if g := c.Tracker.GitHub; len(g.Public) > 0 {
		need(g.PublicIdentity != nil && validIdentity(*g.PublicIdentity),
			"tracker.github.public_identity (a name and an email address, for the public repositories' commits)")
		for _, r := range g.Public {
			if !slices.ContainsFunc(g.Repositories, func(w string) bool { return strings.EqualFold(w, r) }) {
				errs = append(errs, fmt.Errorf("tracker.github.public: %s is not a watched repository", r))
			}
		}
	}
	b := c.Tracker.GitHub.Board
	need(b.ProjectID != "" && b.Login != "" && b.Number > 0 && b.Status.ID != "", "tracker.github.board")
	need(c.Coordinator.Leader.Name != "", "coordinator.leader.name")
	need(c.Coordinator.Deployment != "", "coordinator.deployment")
	need(c.Tracker.GitHub.WriteScope != nil, "tracker.github.write_scope (a list, empty to write nowhere)")
	if c.Tracker.GitHub.WriteScope != nil {
		for _, r := range *c.Tracker.GitHub.WriteScope {
			if !slices.Contains(c.Tracker.GitHub.Repositories, r.Repository) {
				errs = append(errs, fmt.Errorf("tracker.github.write_scope: %q is not a watched repository", r.Repository))
			}
		}
	}
	co := c.Coordinator
	for name, d := range map[string]Duration{
		"tracker.github.poll_interval": c.Tracker.GitHub.PollInterval,
		"coordinator.leader.ttl":       co.Leader.TTL, "coordinator.leader.renew": co.Leader.Renew,
		"coordinator.claims.lease": co.Claims.Lease, "coordinator.claims.grace": co.Claims.Grace,
		"coordinator.intake.wait": co.Intake.Wait, "coordinator.intake.blocker_timeout": co.Intake.BlockerTimeout,
		"coordinator.reconcile.interval": co.Reconcile.Interval, "coordinator.reconcile.settle": co.Reconcile.Settle,
		"coordinator.reconcile.lookback": co.Reconcile.Lookback, "coordinator.sweeps.interval": co.Sweeps.Interval,
		"coordinator.release.interval": co.Release.Interval, "coordinator.release.stall_after": co.Release.StallAfter,
		"usage.poll": c.Usage.Poll, "coordinator.dispatcher.interval": co.Dispatcher.Interval,
		"coordinator.dispatcher.idle_notice": co.Dispatcher.IdleNotice, "coordinator.dispatcher.end_after": co.Dispatcher.EndAfter,
	} {
		if d.Duration < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative", name))
		}
	}
	if co.Leader.TTL.Duration == 0 || co.Leader.Renew.Duration == 0 || co.Leader.Renew.Duration*2 > co.Leader.TTL.Duration {
		errs = append(errs, errors.New("coordinator.leader: ttl and renew are required, and renew at most half of ttl"))
	}
	if d := co.Intake.Duplicates; d != (intake.Duplicates{}) && !(0 < d.Floor && d.Floor <= d.Flag && d.Flag <= d.Refuse && d.Refuse <= 1) {
		errs = append(errs, errors.New("coordinator.intake.duplicates: all three thresholds, 0 < floor ≤ flag ≤ refuse ≤ 1"))
	}
	if b := co.Budget; b != nil {
		if err := b.Policy().Check(); err != nil {
			errs = append(errs, fmt.Errorf("coordinator.budget: %w", err))
		}
		if c.Usage.Dir == "" {
			errs = append(errs, errors.New("coordinator.budget needs usage.dir: without readings every window is unknown"))
		}
	}
	for _, r := range co.Dispatcher.ReviewModels {
		if r.Type != "" || r.Size != "" {
			errs = append(errs, errors.New("coordinator.dispatcher.review_models: no type or size (a review's model does not depend on the issue)"))
		}
	}
	if err := co.Dispatcher.ReviewModels.Check(); err != nil {
		errs = append(errs, fmt.Errorf("coordinator.dispatcher.review_models: %w", err))
	}
	if err := co.Dispatcher.Models.Check(); err != nil {
		errs = append(errs, fmt.Errorf("coordinator.dispatcher.models: %w", err))
	}
	if d := co.Dispatcher; d.Enabled || d.Runner != "" || len(d.Workers) > 0 {
		need(d.Runner != "", "coordinator.dispatcher.runner (the runner's agent)")
		for p, w := range d.Workers {
			if p != "claude" && p != "codex" {
				errs = append(errs, fmt.Errorf("coordinator.dispatcher.workers: %q is not claude or codex", p))
			}
			if w.Agent == "" {
				errs = append(errs, fmt.Errorf("coordinator.dispatcher.workers.%s: an agent", p))
			}
		}
		if d.MaxSessions < 0 || d.MaxSessions > 16 {
			errs = append(errs, fmt.Errorf("coordinator.dispatcher.max_sessions: 0 (6) to 16, not %d", d.MaxSessions))
		}
		for _, x := range []struct {
			key string
			all map[string]map[string]int
		}{{"workers", c.Tracker.GitHub.Workers}, {"reviewers", c.Tracker.GitHub.Reviewers}} {
			key := x.key
			for repo, w := range x.all {
				for p, n := range w {
					if (p != "claude" && p != "codex") || n < 0 || n > 8 {
						errs = append(errs, fmt.Errorf("tracker.github.%s.%s: %s=%d (claude or codex, 0 to 8)", key, repo, p, n))
					}
				}
			}
		}
		if d.Enabled && len(d.Workers) == 0 {
			errs = append(errs, errors.New("coordinator.dispatcher: enabled without workers"))
		}
	}
	if x := co.Ceiling; x != nil {
		if err := c.CeilingLimits().Check(); err != nil {
			errs = append(errs, fmt.Errorf("coordinator.ceiling: %w", err))
		}
		if c.Usage.Dir == "" {
			errs = append(errs, errors.New("coordinator.ceiling needs usage.dir: the counts are read from its sessions folder"))
		}
	}
	if a := co.Auth; a != nil {
		need(a.WarnBefore.Duration > 0 && a.StaleAfter.Duration > 0, "coordinator.auth.warn_before and stale_after")
		if c.Usage.Dir == "" {
			errs = append(errs, errors.New("coordinator.auth needs usage.dir: the checks are read from its auth folder"))
		}
	}
	need(len(c.Tracker.GitHub.Land) == 0 || c.Notifier.Alertmanager != nil,
		"notifier.alertmanager (what is not landed is told in a notice)")
	if a := c.Notifier.Alertmanager; a != nil {
		need(a.URLEnv != "" && a.Service != "", "notifier.alertmanager.url_env and service")
		need(a.Routes["budget"] != "", "notifier.alertmanager.routes.budget")
		need(a.Routes["dispatch"] != "", "notifier.alertmanager.routes.dispatch")
		need(c.Coordinator.Digest == nil || a.Routes["digest"] != "", "notifier.alertmanager.routes.digest")
		if co.Auth != nil {
			need(a.Routes["auth"] != "", "notifier.alertmanager.routes.auth")
		}
	}
	if c.Usage.Dir != "" && !filepath.IsAbs(c.Usage.Dir) {
		errs = append(errs, fmt.Errorf("usage.dir %q: must be an absolute path", c.Usage.Dir))
	}
	for _, r := range c.Tracker.GitHub.Repositories {
		if strings.Count(r, "/") != 1 {
			errs = append(errs, fmt.Errorf("tracker.github.repositories: %q is not owner/name", r))
		}
	}
	return errors.Join(errs...)
}

// Session is what the store tells every transaction: schema, deployment and write scope.
func (c Config) Session() store.Session {
	scope, _ := json.Marshal(*c.Tracker.GitHub.WriteScope) // a list of plain strings: never fails
	return store.Session{Schema: c.Store.Postgres.Schema, Deployment: c.Coordinator.Deployment, WriteScope: string(scope)}
}

// DatabaseURL reads the URL from the environment variable the file names.
func (c Config) DatabaseURL() (string, error) {
	u := os.Getenv(c.Store.Postgres.URLEnv)
	if u == "" {
		return "", fmt.Errorf("%s is not set", c.Store.Postgres.URLEnv)
	}
	return u, nil
}

// GitHubToken reads the token from its file ("~/" is the user's home). It is never printed.
func (c Config) GitHubToken() (string, error) {
	if name := c.Tracker.GitHub.TokenEnv; name != "" {
		if t := strings.TrimSpace(os.Getenv(name)); t != "" {
			return t, nil
		}
		if c.Tracker.GitHub.TokenFile == "" {
			return "", fmt.Errorf("tracker.github.token_env: %s is not set", name)
		}
	}
	path := c.Tracker.GitHub.TokenFile
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, rest)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("tracker.github.token_file: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", errors.New("tracker.github.token_file is empty")
	}
	return t, nil
}

// themeAttribute is a data-* attribute name a theme may set on <html>.
var themeAttribute = regexp.MustCompile(`^data-[a-z][a-z0-9-]*$`)
