package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/store"
)

// Urgent work (DESIGN §10). An issue labelled `urgent` (the owner's /urgent) goes first and
// may use the budget up to its urgent limit (claim_next). When claim_next would hand an agent an
// urgent issue (claims.UrgentWaiting: its own rules) and all of the agent's places are taken by
// routine dispatcher sessions, one routine session is paused: its claim stays open and working
// (paused_at; the dispatcher renews its lease; the release sweep, the ceiling and the session's
// own calls leave it alone) with its worktree, and its session is ended. When no urgent work waits
// for the agent, a paused claim is resumed before any other: a new session of the same agent in
// the same worktree, with a new fence (the paused session's is no good any more), told to go on.

// renewPaused keeps the leases of paused claims (they have no session to heartbeat). It runs
// with the dispatcher off too.
func (d *Dispatcher) renewPaused(ctx context.Context) error {
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update claims set lease_until = now() + make_interval(secs => $1)
			 where paused_at is not null and closed_at is null and state = 'working'`, d.Claims.LeaseDuration().Seconds())
		return err
	})
}

// pauseForUrgent makes way for an urgent issue that waits for the provider: one that can start
// now (a place in its repository, clear of running work) gets it as it is; otherwise one routine
// session of the provider in its repository is paused, the one in its way (Touches) or, with
// every place there taken, the one started last. Held reports whether the urgent issue holds this
// round (it fits, a pause was made, or one is still ending): then paused work, fix rounds and
// reviews of the provider wait; when nothing can make way (no place freed by a pause would let it
// start), they go on.
func (d *Dispatcher) pauseForUrgent(ctx context.Context, provider string, w Worker) (bool, error) {
	held := false
	err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Urgent work the agent could start where it has a place: it gets that place as it is.
		within, err := d.within(ctx, tx, provider, "")
		if err != nil {
			return err
		}
		if fits, err := d.Claims.UrgentWaitingIn(ctx, tx, w.Agent, within); err != nil || fits != "" {
			held = fits != ""
			return err
		}
		// Else the repository of urgent work waiting with no place: a routine session there yields.
		repo, err := d.Claims.UrgentWaitingIn(ctx, tx, w.Agent, nil)
		if err != nil || repo == "" {
			return err
		}
		// Already one paused and its session not gone yet: wait for that place.
		var pending bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from claims c join sessions s on s.id = c.session_id
			 where c.agent = $1 and c.paused_at is not null and c.closed_at is null and s.gone_at is null)`, w.Agent).Scan(&pending); err != nil {
			return err
		}
		if pending {
			held = true
			return nil
		}
		hasRoom := slices.ContainsFunc(within.Repos, func(r string) bool { return strings.EqualFold(r, repo) })
		// The routine claim started last (it has done the least): working, not wrapping up, its
		// session running (started: a start still on its way is never paused).
		const pausable = `
			select c.id::text, s.id::text from claims c join sessions s on s.id = c.session_id
			  join issues i on i.repo = c.repo and i.number = c.issue
			 where c.agent = $1 and c.closed_at is null and c.state = 'working' and c.paused_at is null
			   and c.wrap_up_at is null and not ('urgent' = any(i.labels))
			   and s.started_by = 'dispatcher' and s.state = 'running' and s.gone_at is null`
		// The one in its way (its Touches overlap the urgent issue's), else the one started last
		// (it has done the least).
		urgentBody, err := d.Claims.UrgentBody(ctx, tx, w.Agent, repo)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `select x.id, x.sid, coalesce(i.body, '') from (`+pausable+` and c.repo = $2) x (id, sid)
			 join claims c on c.id::text = x.id left join issues i on i.repo = c.repo and i.number = c.issue
			 order by c.opened_at desc`, w.Agent, repo)
		if err != nil {
			return err
		}
		type routine struct{ id, sid, body string }
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (routine, error) {
			var x routine
			return x, r.Scan(&x.id, &x.sid, &x.body)
		})
		if err != nil {
			return err
		}
		// What blocks it: every claim there, at work or in review, whose Touches overlap. A pause helps only when
		// each is one this agent may pause (another provider's, one in review or a fix round would stay in its way,
		// and the pause would be undone each round).
		blockers, err := claims.Blockers(ctx, tx, repo, urgentBody, "", true, true)
		if err != nil {
			return err
		}
		var pick *routine
		for _, b := range blockers {
			i := slices.IndexFunc(list, func(x routine) bool { return x.id == b.Claim })
			if i < 0 {
				return nil // in its way and not pausable: a pause would not let it start
			}
			if pick == nil {
				pick = &list[i]
			}
		}
		if pick == nil && !hasRoom && len(list) > 0 {
			pick = &list[0] // no place: the one started last frees one
		}
		if pick == nil {
			return nil
		}
		claim, session := pick.id, pick.sid
		// Both rows at once and never waiting: heartbeat and the runner's sync lock the claim, then
		// the session; end_session and the ceiling the other way. Busy, the pause is tried again
		// next round, so it can deadlock with neither.
		var again string
		if err := tx.QueryRow(ctx, pausable+` and c.id = $3::uuid and c.repo = $2 for update of c, s skip locked`, w.Agent, repo, claim).
			Scan(&again, &session); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update claims set paused_at = now() where id = $1::uuid`, claim); err != nil {
			return err
		}
		// The session is ended now: if the end below never reaches it, every later report of it
		// alive makes it an orphan the runner stops. It keeps its place until it is gone.
		if _, err := tx.Exec(ctx, `update sessions set state = 'ended', ended_at = now(), end_reason = 'paused for urgent work'
			 where id = $1::uuid`, session); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			insert into dispatches (session_id, kind, payload)
			select s.id, 'end', jsonb_build_object('provider', s.provider, 'agent', s.agent,
			       'remote', coalesce(s.remote_name, ''), 'worktree', coalesce(s.worktree, ''))
			  from sessions s where s.id = $1::uuid
			on conflict (session_id, kind) do nothing`, session); err != nil {
			return err
		}
		held = true
		d.log().Info("dispatch: a routine session paused for urgent work", "provider", provider, "claim", claim)
		return nil
	})
	return held, err
}

// resumePaused gives one paused claim of the agent a new session, when its old session is gone,
// there is room and routine budget (the caller resumes only while no urgent work waits). Resumed
// reports whether it did.
func (d *Dispatcher) resumePaused(ctx context.Context, provider string, w Worker, repo string) (bool, error) {
	resumed := false
	err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// A paused claim whose session is gone, of an issue still in the write scope (one taken
		// out of it waits, its lease kept, for the owner's /release or the scope).
		rooms, err := d.room(ctx, tx, provider, repo, false)
		if err != nil {
			return err
		}
		// The oldest that may run again: a place in its repository and clear of work started
		// meanwhile, at work or in review, that its Touches overlap; one that must wait holds up no other.
		rows, err := tx.Query(ctx, `select c.id::text from claims c join sessions s on s.id = c.session_id
			 where c.agent = $1 and c.paused_at is not null and c.closed_at is null and c.state = 'working' and s.gone_at is not null
			   and lower(c.repo) = any($2)
			   and `+store.WriteAllowedSQL("c.repo", "c.issue")+`
			 order by c.paused_at`, w.Agent, lower(rooms))
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		var claim string
		for _, id := range ids {
			ok, err := d.clearOf(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if ok {
				claim = id
				break
			}
		}
		if claim == "" {
			return nil
		}
		if _, err := tx.Exec(ctx, `select 1 from claims where id = $1::uuid for update`, claim); err != nil {
			return err
		}
		// Not while urgent work of the agent still runs (a working claim on an urgent issue).
		var urgentRuns bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from claims c join issues i on i.repo = c.repo and i.number = c.issue
			 where c.agent = $1 and c.closed_at is null and c.state = 'working' and c.paused_at is null
			   and 'urgent' = any(i.labels))`, w.Agent).Scan(&urgentRuns); err != nil {
			return err
		}
		if urgentRuns {
			return nil
		}
		if b := d.Claims.Budget; b != nil {
			dec, err := b.Decide(ctx, tx, provider)
			if err != nil {
				return err
			}
			if !dec.Routine {
				return nil
			}
		}
		var sid string
		if err := tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state, last_seen_at)
			values ($1, $2, 'dispatcher', 'starting', now()) returning id::text`, w.Agent, provider).Scan(&sid); err != nil {
			return err
		}
		// A new fence: the paused session's token is no good for the resumed one; its activity
		// clock starts again (the pause is no stall).
		if _, err := tx.Exec(ctx, `update claims set session_id = $2::uuid, fence = nextval('fence_seq'), last_activity_at = now()
			 where id = $1::uuid`, claim, sid); err != nil {
			return err
		}
		if err := d.queueStart(ctx, tx, sid, nil); err != nil { // reads paused_at: the prompt says go on
			return err
		}
		if _, err := tx.Exec(ctx, `update claims set paused_at = null where id = $1::uuid`, claim); err != nil {
			return err
		}
		resumed = true
		d.log().Info("dispatch: a paused session resumed", "provider", provider, "claim", claim)
		return nil
	})
	return resumed, err
}
