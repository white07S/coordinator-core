package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/ceiling"
	"github.com/white07S/coordinator-core/internal/claims"
	ownercmds "github.com/white07S/coordinator-core/internal/commands"
	"github.com/white07S/coordinator-core/internal/digest"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/mcpserver"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/reconcile"
	"github.com/white07S/coordinator-core/internal/releasesweep"
	"github.com/white07S/coordinator-core/internal/splits"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/sweeps"
	"github.com/white07S/coordinator-core/internal/usage"
)

// app is every part of the coordinator, built from one configuration and sharing one store, one
// GitHub client (one rate-limit budget) and one leader lease.
type app struct {
	cfg       config.Config
	store     *store.Store
	log       *slog.Logger
	lease     *leader.Lease
	claims    *claims.Service
	intake    *intake.Service
	outbox    *outbox.Worker
	poller    *poller.Poller
	sweeps    *sweeps.Sweeper
	release   *releasesweep.Sweep
	recon     *reconcile.Reconciler
	usage     *usage.Recorder      // nil without usage.dir: no readings, every window unknown
	budget    *budget.Watch        // nil without a budget or a notifier: no notices
	auth      *auth.Watch          // nil without coordinator.auth
	ceiling   *ceiling.Watch       // nil without coordinator.ceiling
	digest    *digest.Digest       // nil without coordinator.digest
	splits    *splits.Creator      // split proposals of size L issues
	dispatch  *dispatch.Dispatcher // nil unless coordinator.dispatcher.enabled
	lander    *prflow.Lander       // nil unless a repository sets land
	runnerAPI *dispatch.API        // the runner's API; refuses every token when no runner is named

	epochStarted func(fence int64) // tests: after the rebuild, before the writers start
}

// cleanupTimeout bounds each act of a stop that must reach the database (DESIGN §6).
const cleanupTimeout = 5 * time.Second

// newClaims is the claims service as configured, its budget gate included.
func newClaims(cfg config.Config, s *store.Store) *claims.Service {
	gh, co := cfg.Tracker.GitHub, cfg.Coordinator
	svc := &claims.Service{Store: s, Board: gh.Board, Public: gh.IsPublic, PublicOwnerLabel: gh.PublicOwnerLabel, Lease: co.Claims.Lease.Duration, Grace: co.Claims.Grace.Duration,
		// Work is handed out only from a mirror polled within two intervals (DESIGN §6).
		Fresh: 2 * or(gh.PollInterval.Duration, poller.DefaultInterval)}
	if co.Budget != nil {
		policy := co.Budget.Policy()
		policy.Logins = cfg.AuthPolicy()
		svc.Budget = &policy
	}
	return svc
}

// dispatchWorkers is each provider's worker agent.
func dispatchWorkers(cfg config.Config) map[string]dispatch.Worker {
	out := map[string]dispatch.Worker{}
	for p, w := range cfg.Coordinator.Dispatcher.Workers {
		out[p] = dispatch.Worker{Agent: w.Agent}
	}
	return out
}

// dispatchPlaces is how many dispatcher sessions run at once, as configured.
func dispatchPlaces(cfg config.Config) dispatch.Places {
	return dispatch.Places{Max: cfg.Coordinator.Dispatcher.MaxSessions, Repo: cfg.Tracker.GitHub.RepoWorkers(),
		Review: cfg.Tracker.GitHub.RepoReviewers(), Weight: cfg.Tracker.GitHub.Weights}
}

// build makes every part. notifier may be nil: then no part sends notices.
func build(cfg config.Config, s *store.Store, client *github.Client, notifier notify.Notifier, log *slog.Logger) (*app, error) {
	gh, co := cfg.Tracker.GitHub, cfg.Coordinator
	repos := make([]github.Repo, len(gh.Repositories))
	for i, r := range gh.Repositories {
		repos[i] = github.Repo(r)
	}
	lease := leader.New(s, co.Leader.Name, or(co.Leader.TTL.Duration, 30*time.Second))
	claimSvc := newClaims(cfg, s)
	var watch *budget.Watch
	var logins *auth.Watch
	if lp := cfg.AuthPolicy(); lp != nil {
		logins = &auth.Watch{Store: s, Source: auth.Dir{Path: cfg.Usage.Dir, Log: log}, Policy: *lp, Log: log}
		if notifier != nil {
			logins.Incidents = &notify.Incidents{Notifier: notifier}
			logins.Route = cfg.Notifier.Alertmanager.Routes["auth"]
		}
	}
	if co.Budget != nil {
		policy := co.Budget.Policy()
		policy.Logins = cfg.AuthPolicy()
		if notifier != nil {
			watch = &budget.Watch{Store: s, Policy: policy, Incidents: &notify.Incidents{Notifier: notifier},
				Route: cfg.Notifier.Alertmanager.Routes["budget"], Log: log}
		}
	}
	var ceil *ceiling.Watch
	if lim := cfg.CeilingLimits(); lim != nil {
		ceil = &ceiling.Watch{Store: s, Claims: claimSvc, Lease: lease, GitHub: client,
			Source: ceiling.Dir{Path: cfg.Usage.Dir, Log: log}, Limits: *lim, Log: log}
	}
	dc := co.Dispatcher
	// Always built: disabled, it starts nothing new but still watches the sessions already running.
	disp := &dispatch.Dispatcher{Enabled: dc.Enabled, Runner: dc.Runner, Store: s, Claims: claimSvc, Lease: lease,
		GitHub: client, Models: dc.Models, ReviewModels: dc.ReviewModels, WorkRules: dc.Rules.Work, ReviewRules: dc.Rules.Review, PublicRules: dc.Rules.Public,
		PublicIdentity: publicIdentity(cfg.Tracker.GitHub.PublicIdentity), Workers: dispatchWorkers(cfg),
		Places: dispatchPlaces(cfg), MergeBase: gh.MergeBase, IdleNotice: dc.IdleNotice.Duration,
		EndAfter: dc.EndAfter.Duration, Interval: dc.Interval.Duration, Log: log,
		// The review stage: the machine user's pull requests, reviewed through /review.
		WorkerLogin: gh.Worker, ReviewURL: "http://" + cfg.Server.Listen + "/review"}
	if notifier != nil && cfg.Notifier.Alertmanager != nil {
		disp.Incidents, disp.Route = &notify.Incidents{Notifier: notifier}, cfg.Notifier.Alertmanager.Routes["dispatch"]
		disp.OwnerTokenExpires = cfg.Tracker.GitHub.OwnerTokenExpires
	}
	api := &dispatch.API{Store: s, Claims: claimSvc, Lease: lease, RunnerAgent: dc.Runner, Enabled: dc.Enabled, Log: log,
		AgentOf: func(ctx context.Context, token string) (string, error) { return mcpserver.AgentForToken(ctx, s, token) }}
	in, err := intake.New(s, gh.Repositories, gh.Board)
	if err != nil {
		return nil, err
	}
	in.Public = gh.IsPublic
	in.GitHub, in.Log = client, log
	in.ReadyAgents = co.Intake.ReadyAgents // who may pass the owner's approval for Todo
	if co.Intake.Wait.Duration != 0 {
		in.Wait = co.Intake.Wait.Duration
	}
	if co.Intake.BlockerTimeout.Duration != 0 {
		in.PendingBlockerTimeout = co.Intake.BlockerTimeout.Duration
	}
	if co.Intake.Duplicates != (intake.Duplicates{}) {
		in.Duplicates = co.Intake.Duplicates
	}
	p := &poller.Poller{Store: s, GitHub: client, Leader: lease, Log: log, Config: poller.Config{
		Repositories: repos, BoardLogin: gh.Board.Login, BoardNumber: gh.Board.Number, Interval: gh.PollInterval.Duration, WorkerLogin: gh.Worker}}
	prflow.Register(p, claimSvc)
	// The owner's commands: /assign gives the issue to the provider's dispatcher worker,
	// or to the provider's own agent where there is none.
	ownercmds.Register(p, &ownercmds.Handler{Claims: claimSvc, Owner: gh.Board.Login, Agents: dc.AssignAgents()})
	var rec *usage.Recorder
	if cfg.Usage.Dir != "" {
		rec = &usage.Recorder{Store: s, Source: usage.Dir{Path: cfg.Usage.Dir, Log: log},
			Interval: cfg.Usage.Poll.Duration, Log: log}
	}
	var dig *digest.Digest
	if at, ok := cfg.DigestAt(); ok && notifier != nil {
		dig = &digest.Digest{Store: s, Lease: lease, Notifier: notifier, Route: cfg.Notifier.Alertmanager.Routes["digest"],
			At: at, Board: claimSvc.BoardKey(), Log: log}
	}
	deliveries := &outbox.Worker{Store: s, GitHub: client, Leader: lease, Log: log}
	var lander *prflow.Lander
	if len(gh.Land) > 0 {
		lander = &prflow.Lander{Store: s, Lease: lease, GitHub: client, Rules: gh.Land, WorkerLogin: gh.Worker,
			Public: gh.IsPublic, Dispatcher: dc.Enabled, Log: log}
		if notifier != nil && cfg.Notifier.Alertmanager != nil {
			lander.Incidents, lander.Route = &notify.Incidents{Notifier: notifier}, cfg.Notifier.Alertmanager.Routes["dispatch"]
		}
		deliveries.Land = lander.Deliver
	}
	return &app{
		lander: lander,
		splits: &splits.Creator{Store: s, Lease: lease, Intake: in, Board: claimSvc.BoardKey(), Public: gh.IsPublic, Log: log,
			SubIssues: func(ctx context.Context, repo string, issue int) (int, error) {
				subs, err := client.SubIssues(ctx, github.Repo(repo), issue)
				return len(subs), err
			}},
		digest: dig,
		usage:  rec, budget: watch, auth: logins, ceiling: ceil, dispatch: disp, runnerAPI: api,
		cfg: cfg, store: s, log: log, lease: lease, claims: claimSvc, intake: in, poller: p,
		outbox: deliveries,
		sweeps: &sweeps.Sweeper{Store: s, Leader: lease, Repositories: repos},
		release: &releasesweep.Sweep{Claims: claimSvc, GitHub: client, Leader: lease, Repositories: repos, Log: log,
			StallAfter: co.Release.StallAfter.Duration, Interval: co.Release.Interval.Duration,
			RunnerWindow: 2 * time.Minute,
			PollInterval: gh.PollInterval.Duration},
		recon: &reconcile.Reconciler{Store: s, GitHub: client, Leader: lease, Board: gh.Board, Claims: claimSvc,
			Repos: gh.Repositories, Log: log, Settle: co.Reconcile.Settle.Duration, Lookback: co.Reconcile.Lookback.Duration},
	}, nil
}

// run holds the leader lease and, while it is held, runs the leader's parts until ctx ends (the
// MCP endpoint is served by the caller in every instance). Each term of leadership (an epoch, one
// fence) starts as DESIGN §6 says: the release sweep once, then the mirror rebuild, retried until
// it succeeds, and only then the writers: the outbox, the poller, intake's follow-ups, the release
// sweep, reconcile and the mirror sweeps. When the lease is lost, the epoch's parts are stopped and
// the next epoch starts from the rebuild again. Step 3 (sessions against what really runs) arrives
// with the dispatcher.
func (a *app) run(ctx context.Context) {
	renew := or(a.cfg.Coordinator.Leader.Renew.Duration, 10*time.Second)
	// Given up only after every part has stopped: a part's last act (the outbox handing back a
	// row in flight) still needs the lease. Bounded, so a stop never waits on a dead database.
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if err := a.lease.Release(cctx); err != nil {
			a.log.Warn("coordinator: releasing the leader lease failed; it expires on its own", "err", err)
		}
	}()
	var lease sync.WaitGroup
	defer lease.Wait()
	lease.Go(func() { a.holdLease(ctx, renew) })
	for ctx.Err() == nil {
		if !a.leading() {
			sleep(ctx, renew)
			continue
		}
		a.epoch(ctx, renew)
	}
}

// epoch runs the leader's parts for one fence, until the lease is lost or ctx ends.
func (a *app) epoch(ctx context.Context, renew time.Duration) {
	fence := a.lease.Fence()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { // the epoch ends when the fence changes (lost, or lost and taken again)
		for sleep(ctx, renew/2) {
			if a.lease.Fence() != fence {
				a.log.Warn("coordinator: leadership lost; stopping the leader's parts", "fence", fence)
				cancel()
			}
		}
	})
	a.log.Info("coordinator: leader", "fence", fence)
	a.release.Epoch(time.Now())                                      // step 3: the runner reports live sessions before they can expire
	if err := a.release.Sweep(ctx); err != nil && ctx.Err() == nil { // step 4
		a.log.Warn("coordinator: first release sweep failed", "err", err)
	}
	for { // step 5: nothing writes from the mirror before it is rebuilt
		err := a.poller.Poll(ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		a.log.Warn("coordinator: mirror rebuild failed; trying again", "err", err)
		if !sleep(ctx, renew) {
			return
		}
	}
	if a.epochStarted != nil {
		a.epochStarted(fence)
	}
	part := func(name string, run func(context.Context) error) {
		wg.Go(func() {
			if err := run(ctx); err != nil && ctx.Err() == nil {
				a.log.Error("coordinator: a part stopped", "part", name, "err", err)
				cancel() // the epoch ends; the next one starts every part again
			}
		})
	}
	part("outbox", a.outbox.Run) // step 6, then step 7
	part("poller", a.poller.Run)
	part("intake", func(ctx context.Context) error { a.intake.Run(ctx, a.log); return nil })
	part("release", a.release.Run)
	part("reconcile", func(ctx context.Context) error {
		return a.recon.Run(ctx, or(a.cfg.Coordinator.Reconcile.Interval.Duration, time.Minute))
	})
	if a.usage != nil {
		part("usage", a.usage.Run)
	}
	if a.budget != nil {
		part("budget", a.budget.Run)
	}
	if a.auth != nil {
		part("auth", a.auth.Run)
	}
	if a.ceiling != nil {
		part("ceiling", a.ceiling.Run)
	}
	if a.digest != nil {
		part("digest", a.digest.Run)
	}
	part("splits", a.splits.Run)
	if a.lander != nil {
		part("land", a.lander.Run)
	}
	if a.dispatch != nil {
		part("dispatch", a.dispatch.Run)
	}
	part("sweeps", func(ctx context.Context) error {
		every(ctx, or(a.cfg.Coordinator.Sweeps.Interval.Duration, time.Minute), func() {
			if err := a.sweeps.Sweep(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, leader.ErrNotLeader) {
				a.log.Warn("sweeps: round failed", "err", err)
			}
		})
		return nil
	})
}

// holdLease takes and renews the leader lease every renew until ctx ends.
func (a *app) holdLease(ctx context.Context, renew time.Duration) {
	every(ctx, renew, func() {
		if err := a.store.TouchDeployment(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("coordinator: marking the deployment live", "err", err)
		}
		was := a.leading()
		ok, err := a.lease.TryAcquire(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			a.log.Warn("coordinator: leader lease", "err", err)
		case was && !ok:
			a.log.Warn("coordinator: lost the leader lease")
		}
	})
}

func (a *app) leading() bool { return a.lease.Fence() != 0 }

// every runs f now and then every d until ctx ends.
func every(ctx context.Context, d time.Duration, f func()) {
	for {
		f()
		if !sleep(ctx, d) {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func or(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// publicIdentity is the configuration's public identity for the dispatcher, nil without one.
func publicIdentity(id *config.Identity) *dispatch.Identity {
	if id == nil {
		return nil
	}
	return &dispatch.Identity{Name: id.Name, Email: id.Email}
}
