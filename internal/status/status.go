// Package status is the status page's data (DESIGN "Status page"): one read-only snapshot
// of what the store holds, so that any instance, leader or not, can answer. It decides nothing
// and writes nothing; the judgements it shows (budget, logins) are the gate's own functions.
package status

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// Inputs is what the snapshot needs from the configuration.
type Inputs struct {
	Deployment        string
	LeaderName        string
	Budget            *budget.Policy // nil: no budget configured
	Logins            *auth.Policy   // nil: logins not watched
	DispatcherEnabled bool           // coordinator.dispatcher.enabled
	PollInterval      time.Duration  // the mirror counts as fresh within two of these
	// Dispatch answers what the dispatcher would (its Claims, Places and Workers are enough);
	// nil: no lanes.
	Dispatch *dispatch.Dispatcher
}

// Snapshot is GET /api/status.
type Snapshot struct {
	At         time.Time  `json:"at"` // the database's clock
	Deployment string     `json:"deployment"`
	Dispatcher Dispatcher `json:"dispatcher"`
	Leader     Leader     `json:"leader"`
	Providers  []Provider `json:"providers"`
	Machine    Machine    `json:"machine"`
	Lanes      []Lane     `json:"lanes"` // one per written repository
	Claims     []Claim    `json:"claims"`
	Sessions   []Session  `json:"sessions"`
	Outbox     Outbox     `json:"outbox"`
	Mirror     []Mirror   `json:"mirror"`
	Runners    []Runner   `json:"runners"`
	Events     []Event    `json:"events"`
}

// Dispatcher is whether worker sessions start: the configuration's flag and the owner's runtime
// switch (the `switches` row named dispatcher), unless the deploy hold is on. A missing table or
// row is off.
type Dispatcher struct {
	ConfigEnabled bool       `json:"config_enabled"`
	Switch        bool       `json:"switch"`
	SwitchKnown   bool       `json:"switch_known"` // the table and the row exist
	SwitchAt      *time.Time `json:"switch_at"`
	SwitchBy      string     `json:"switch_by"`
	SwitchReason  string     `json:"switch_reason"`
	Hold          *Hold      `json:"hold"` // nil: no deploy hold
	On            bool       `json:"on"`   // enabled, switched on and not held
}

// Hold is the deploy hold while it is on: no new session of any kind starts.
type Hold struct {
	At     time.Time `json:"at"`
	By     string    `json:"by"`
	Reason string    `json:"reason"`
}

// Leader is the leader lease.
type Leader struct {
	Name       string     `json:"name"`
	Holder     *string    `json:"holder"`
	Fence      int64      `json:"fence"`
	LeaseUntil *time.Time `json:"lease_until"` // nil: never held
	Held       bool       `json:"held"`        // unexpired
}

// Provider is one provider's budget and login.
type Provider struct {
	Name    string   `json:"name"`
	Routine *float64 `json:"routine"` // limits, nil without a budget for it
	Urgent  *float64 `json:"urgent"`
	Windows []Window `json:"windows"`
	// The gate's own view: whether routine and urgent work may start now, and why not.
	Known      bool   `json:"known"`
	RoutineOK  bool   `json:"routine_ok"`
	UrgentOK   bool   `json:"urgent_ok"`
	Why        string `json:"why"`
	Login      *Login `json:"login"` // nil when logins are not watched
	Configured bool   `json:"configured"`
}

// Window is a usage window's latest reading.
type Window struct {
	Name        string     `json:"name"`
	Required    bool       `json:"required"` // the budget needs it known
	UsedPercent float64    `json:"used_percent"`
	ResetsAt    *time.Time `json:"resets_at"`
	MeasuredAt  time.Time  `json:"measured_at"`
	ReadAt      time.Time  `json:"read_at"`
}

// Login is a provider's login health as auth.Judge sees it.
type Login struct {
	Health    string     `json:"health"` // unknown, ok, expiring, failed
	Reason    string     `json:"reason"`
	ExpiresAt *time.Time `json:"expires_at"`
	CheckedAt *time.Time `json:"checked_at"`
}

// Claim is an open claim.
type Claim struct {
	Repo           string     `json:"repo"`
	Issue          int        `json:"issue"`
	Title          *string    `json:"title"`
	Agent          string     `json:"agent"`
	State          string     `json:"state"`
	Fence          int64      `json:"fence"`
	OpenedAt       time.Time  `json:"opened_at"`
	LastActivityAt time.Time  `json:"last_activity_at"`
	LeaseUntil     *time.Time `json:"lease_until"`
	SessionID      *string    `json:"session_id"`
	Tokens         *int64     `json:"tokens"`
	Pull           *int       `json:"pull"`
	ConflictSince  *time.Time `json:"conflict_since"`   // its pull request conflicts with its base
	ChecksRedSince *time.Time `json:"checks_red_since"` // its pull request's checks failed on its head
	Fixing         *string    `json:"fixing"`           // a round under way: changes, conflict or checks
	Handoff        *string    `json:"handoff"`          // a commit waiting for a maintainer's push, until its pull request is open
	// Why changes are still requested after a fix round ended: unstarted, unpushed or unanswered.
	Waiting *string `json:"waiting"`
	// Why an owed fix round did not start, its cause gone: conflict, findings or checks.
	Skipped *string `json:"skipped"`
	// What else, other than a place, keeps the fix round for requested changes from starting.
	Held *string `json:"held"`
}

// Session is a dispatcher session: those still open and those ended within the last day.
type Session struct {
	ID         string     `json:"id"`
	Agent      string     `json:"agent"`
	Provider   string     `json:"provider"`
	Model      *string    `json:"model"`
	Repo       *string    `json:"repo"`
	Issue      *int       `json:"issue"`
	State      string     `json:"state"`
	Activity   *string    `json:"activity"`
	ActivityAt *time.Time `json:"activity_at"`
	StartedAt  time.Time  `json:"started_at"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	GoneAt     *time.Time `json:"gone_at"`
	EndedAt    *time.Time `json:"ended_at"`
	EndReason  *string    `json:"end_reason"`
}

// Outbox is the writes waiting, held and failed.
type Outbox struct {
	Pending  int64    `json:"pending"`
	Inflight int64    `json:"inflight"`
	Held     int64    `json:"held"` // outside the write scope: "would write"
	Dead     int64    `json:"dead"` // failed for good
	Failed   []Failed `json:"failed"`
}

// Failed is one of the last dead outbox rows.
type Failed struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"`
	OrderKey  string    `json:"order_key"`
	Attempts  int       `json:"attempts"`
	Error     *string   `json:"error"`
	CreatedAt time.Time `json:"created_at"`
}

// Mirror is one repository's GitHub mirror: when each stream was last polled.
type Mirror struct {
	Repo     string    `json:"repo"`
	PolledAt time.Time `json:"polled_at"` // the oldest of its streams
	Fresh    bool      `json:"fresh"`     // within two poll intervals, as claim_next requires
	Streams  []Stream  `json:"streams"`
}

// Stream is one cursor.
type Stream struct {
	Name      string    `json:"name"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Runner is a runner's last sync.
type Runner struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// Event is an audit log entry: the store keeps no notices (they live in the notifier), so the
// page shows these and the budget and login states the notices are made from.
type Event struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Repo   *string   `json:"repo"`
	Issue  *int      `json:"issue"`
}

// Read takes the snapshot in one read-only transaction.
func Read(ctx context.Context, s *store.Store, in Inputs) (Snapshot, error) {
	var snap Snapshot
	err := s.InTx(ctx, pgx.RepeatableRead, func(ctx context.Context, tx pgx.Tx) error {
		snap = Snapshot{Deployment: in.Deployment}
		if _, err := tx.Exec(ctx, `select set_config('transaction_read_only', 'on', true)`); err != nil {
			return err
		}
		for _, step := range readSteps {
			if err := step(ctx, tx, in, &snap); err != nil {
				return err
			}
		}
		return nil
	})
	return snap, err
}

// readSteps fill the snapshot, in order, inside Read's read-only transaction.
var readSteps = []func(context.Context, pgx.Tx, Inputs, *Snapshot) error{
	readClock, readDispatcher, readLeader, readProviders, readClaims, readHeld, readSessions, readOutbox,
	readMirror, readRunners, readEvents, readLanes,
}

func readClock(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	return tx.QueryRow(ctx, `select now()`).Scan(&snap.At)
}

// readDispatcher reads the owner's runtime switch and the deploy hold (migration 0023). Before
// the table exists in this deployment's schema, or without a row, the switch or hold is off.
func readDispatcher(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	d := &snap.Dispatcher
	d.ConfigEnabled = in.DispatcherEnabled
	var exists bool
	if err := tx.QueryRow(ctx, `select to_regclass(format('%I.switches', current_schema())) is not null`).Scan(&exists); err != nil {
		return err
	}
	if exists {
		rows, err := tx.Query(ctx, `select name, is_on, at, by_whom, reason from switches where name = any($1)`,
			[]string{switches.Dispatcher, switches.DeployHold})
		if err != nil {
			return err
		}
		var name, by, reason string
		var on bool
		var at time.Time
		if _, err := pgx.ForEachRow(rows, []any{&name, &on, &at, &by, &reason}, func() error {
			switch {
			case name == switches.Dispatcher:
				set := at
				d.SwitchKnown, d.Switch, d.SwitchAt, d.SwitchBy, d.SwitchReason = true, on, &set, by, reason
			case on:
				d.Hold = &Hold{At: at, By: by, Reason: reason}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	d.On = d.ConfigEnabled && d.Switch && d.Hold == nil
	return nil
}

func readLeader(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	snap.Leader.Name = in.LeaderName
	err := tx.QueryRow(ctx, `select holder::text, fence, nullif(lease_until, '-infinity'), holder is not null and lease_until > now()
		  from leader where name = $1`, in.LeaderName).Scan(&snap.Leader.Holder, &snap.Leader.Fence, &snap.Leader.LeaseUntil, &snap.Leader.Held)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func readProviders(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	rows, err := tx.Query(ctx, `select name from providers order by name`)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	snap.Providers = []Provider{}
	for _, name := range names {
		p := Provider{Name: name, Windows: []Window{}, Known: true, RoutineOK: true, UrgentOK: true}
		var required []string
		if in.Budget != nil {
			if l, ok := in.Budget.Providers[name]; ok {
				p.Configured, required = true, l.Windows
				p.Routine, p.Urgent = &l.Routine, &l.Urgent
			}
		}
		rows, err := tx.Query(ctx, `select distinct on (window_name) window_name, used_percent::float8, resets_at, measured_at, read_at
			  from usage_readings where not cleared and provider = $1 order by window_name, measured_at desc`, name)
		if err != nil {
			return err
		}
		ws, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Window, error) {
			var w Window
			return w, r.Scan(&w.Name, &w.UsedPercent, &w.ResetsAt, &w.MeasuredAt, &w.ReadAt)
		})
		if err != nil {
			return err
		}
		for i := range ws {
			ws[i].Required = slices.Contains(required, ws[i].Name)
		}
		p.Windows = ws
		if p.Configured {
			st, err := in.Budget.Evaluate(ctx, tx, name)
			if err != nil {
				return err
			}
			p.Known = st.Known
			// The gate's own rule, with its one-session allowance while a reading is unknown.
			n, err := budget.Working(ctx, tx, name)
			if err != nil {
				return err
			}
			v := in.Budget.Verdict(st, n)
			p.RoutineOK, p.UrgentOK, p.Why = v.Routine, v.Urgent, v.Reason
		}
		if in.Logins != nil {
			st, err := in.Logins.Judge(ctx, tx, name)
			if err != nil {
				return err
			}
			l := &Login{Health: st.Health.String(), Reason: st.Reason}
			if !st.ExpiresAt.IsZero() {
				l.ExpiresAt = &st.ExpiresAt
			}
			if !st.CheckedAt.IsZero() {
				l.CheckedAt = &st.CheckedAt
			}
			p.Login = l
			// A failed login holds the provider back as the gate does (budget.Policy.Logins).
			if st.Health == auth.Failed && p.Configured {
				p.RoutineOK, p.UrgentOK, p.Why = false, false, st.Reason
			}
		}
		snap.Providers = append(snap.Providers, p)
	}
	return nil
}

func readClaims(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	rows, err := tx.Query(ctx, `select c.repo, c.issue, i.title, c.agent, c.state, c.fence, c.opened_at, c.last_activity_at,
		       c.lease_until, c.session_id::text, c.tokens, c.pull_number, c.conflict_at, c.checks_red_at,
		       case when c.fix_base_sha is not null then coalesce(c.fix_reason, 'changes') end,
		       case when c.pull_number is null then c.handoff_sha end,
		       case when c.changes_requested and c.fix_base_sha is null and c.fix_abandoned_at is not null
		            and not c.fix_owed then c.fix_waiting end,
		       case when not c.changes_requested and c.fix_base_sha is null then c.fix_skipped end
		  from claims c left join issues i on i.repo = c.repo and i.number = c.issue
		 where c.closed_at is null order by c.opened_at`)
	if err != nil {
		return err
	}
	snap.Claims, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Claim, error) {
		var c Claim
		return c, r.Scan(&c.Repo, &c.Issue, &c.Title, &c.Agent, &c.State, &c.Fence, &c.OpenedAt, &c.LastActivityAt,
			&c.LeaseUntil, &c.SessionID, &c.Tokens, &c.Pull, &c.ConflictSince, &c.ChecksRedSince, &c.Fixing, &c.Handoff, &c.Waiting, &c.Skipped)
	})
	return err
}

// readHeld says on each claim what its requested changes wait for, as the dispatcher decides it.
func readHeld(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	if in.Dispatch == nil {
		return nil
	}
	held, err := in.Dispatch.FixHolds(ctx, tx)
	if err != nil {
		return err
	}
	for _, h := range held {
		for i := range snap.Claims {
			if c := &snap.Claims[i]; c.Repo == h.Repo && c.Issue == h.Issue {
				c.Held = &h.Why
			}
		}
	}
	return nil
}

func readSessions(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	rows, err := tx.Query(ctx, `select id::text, agent, provider, model, repo, issue, state, activity, activity_at, created_at,
		       last_seen_at, gone_at, ended_at, end_reason
		  from sessions where started_by = 'dispatcher' and (ended_at is null or ended_at > now() - interval '24 hours')
		 order by ended_at is not null, created_at desc limit 50`)
	if err != nil {
		return err
	}
	snap.Sessions, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) {
		var s Session
		return s, r.Scan(&s.ID, &s.Agent, &s.Provider, &s.Model, &s.Repo, &s.Issue, &s.State, &s.Activity, &s.ActivityAt,
			&s.StartedAt, &s.LastSeenAt, &s.GoneAt, &s.EndedAt, &s.EndReason)
	})
	return err
}

func readOutbox(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	o := &snap.Outbox
	if err := tx.QueryRow(ctx, `select count(*) filter (where state = 'pending'), count(*) filter (where state = 'inflight'),
		       count(*) filter (where state = 'held'), count(*) filter (where state = 'dead')
		  from outbox where state <> 'done'`).Scan(&o.Pending, &o.Inflight, &o.Held, &o.Dead); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select id, kind, order_key, attempts, last_error, created_at
		  from outbox where state = 'dead' order by id desc limit 5`)
	if err != nil {
		return err
	}
	o.Failed, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Failed, error) {
		var f Failed
		return f, r.Scan(&f.ID, &f.Kind, &f.OrderKey, &f.Attempts, &f.Error, &f.CreatedAt)
	})
	return err
}

// readMirror: the streams the poller keeps per repository; the board's cursor is keyed by the
// board, not a repository, and is listed as its own row.
func readMirror(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	fresh := 2 * in.PollInterval
	rows, err := tx.Query(ctx, `select repo, stream, updated_at from cursors
		 where stream in ('issues', 'comments', 'pulls', 'board') order by repo, stream`)
	if err != nil {
		return err
	}
	type cursor struct {
		repo, stream string
		at           time.Time
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cursor, error) {
		var c cursor
		return c, r.Scan(&c.repo, &c.stream, &c.at)
	})
	if err != nil {
		return err
	}
	snap.Mirror = []Mirror{}
	for _, c := range cs {
		n := len(snap.Mirror)
		if n == 0 || snap.Mirror[n-1].Repo != c.repo {
			snap.Mirror = append(snap.Mirror, Mirror{Repo: c.repo, PolledAt: c.at})
			n++
		}
		m := &snap.Mirror[n-1]
		m.Streams = append(m.Streams, Stream{Name: c.stream, UpdatedAt: c.at})
		if c.at.Before(m.PolledAt) {
			m.PolledAt = c.at
		}
	}
	for i := range snap.Mirror {
		m := &snap.Mirror[i]
		m.Fresh = fresh > 0 && snap.At.Sub(m.PolledAt) <= fresh && complete(m.Streams)
	}
	return nil
}

// complete says whether a repository's mirror has all three streams the release sweep requires
// of a fresh one (issues, comments, pulls); the board's row has its one stream.
func complete(streams []Stream) bool {
	n := 0
	for _, st := range streams {
		switch st.Name {
		case "issues", "comments", "pulls":
			n++
		case "board":
			return len(streams) == 1
		}
	}
	return n == 3
}

func readRunners(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	rows, err := tx.Query(ctx, `select runner, at from runner_syncs order by runner`)
	if err != nil {
		return err
	}
	snap.Runners, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Runner, error) {
		var x Runner
		return x, r.Scan(&x.Name, &x.At)
	})
	return err
}

func readEvents(ctx context.Context, tx pgx.Tx, _ Inputs, snap *Snapshot) error {
	// Not the detail: whatever a writer of the audit log puts there would reach the page.
	rows, err := tx.Query(ctx, `select at, actor, action, repo, issue from audit_log order by id desc limit 10`)
	if err != nil {
		return err
	}
	snap.Events, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		return e, r.Scan(&e.At, &e.Actor, &e.Action, &e.Repo, &e.Issue)
	})
	return err
}
