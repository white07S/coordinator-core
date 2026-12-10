// Package claims decides who works on which issue
// (docs/DESIGN.md §2). A claim is a row; at most one is open per issue (a unique index) and per
// session. Every worker action after the claim presents its token (claim id and fence) and is refused
// once the claim is no longer that session's. Labels, Status, the comment and the branch follow
// through the outbox, in the same transaction.
package claims

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/requests"
	"github.com/white07S/coordinator-core/internal/store"
)

// Service is the claims of one coordinator.
type Service struct {
	Store *store.Store
	Board board.IDs
	// Public says whether a repository is public (nil: none is). The coordinator's comments
	// there name no agent and show no error detail or configured number (IsPublic), and a claim's
	// owner label is PublicOwnerLabel ("owner:agent" when empty).
	Public           func(repo string) bool
	PublicOwnerLabel string
	// Lease is how long a claim lives without a heartbeat (default 15 min; sessions beat every 5).
	Lease time.Duration
	// Grace is how long an unassigned issue in Todo waits for the owner to assign it before any
	// agent may take it (default 30 min).
	Grace time.Duration
	// Fresh, when set, hands out work only from repositories whose mirror was polled within it:
	// all three core cursors (issues, comments, pulls) updated since. After an outage the mirror
	// may show issues the owner has since closed or taken; the server sets it to two poll
	// intervals (DESIGN §6). Zero checks nothing (tests that mirror by hand).
	Fresh time.Duration
	// Budget, when set, is the gate (DESIGN §8): a provider at its limit gets no new work,
	// and while its usage is unknown only one of its sessions works at a time. Nil: no gate.
	Budget *budget.Policy

	beforeRecheck func() // tests: after a candidate is read, before it is locked and checked again
}

func (s *Service) lease() time.Duration { return or(s.Lease, 15*time.Minute) }

// LeaseDuration is how long a claim lives without a heartbeat.
func (s *Service) LeaseDuration() time.Duration { return s.lease() }
func (s *Service) grace() time.Duration         { return or(s.Grace, 30*time.Minute) }

func or(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

func (s *Service) boardKey() string { return fmt.Sprintf("%s/%d", s.Board.Login, s.Board.Number) }

// BoardKey is the board's key in the mirror (board_items.board).
func (s *Service) BoardKey() string { return s.boardKey() }

// Refusals.
var (
	ErrReleased      = errors.New("claims: this claim is no longer yours (released, expired or taken over)")
	ErrSessionClaim  = errors.New("claims: this session already holds an issue: one at a time")
	ErrNotYours      = errors.New("claims: not this agent's session")
	ErrSessionEnded  = errors.New("claims: the session has ended")
	ErrHandoff       = errors.New("claims: hand-off refused")
	ErrRequestReused = requests.ErrRequestReused
	ErrBadRequest    = requests.ErrBadRequest
)

// Claim is what a session holds: present ID and Fence on every later action.
type Claim struct {
	ID        string `json:"claim_id"`
	Fence     int64  `json:"fence"`
	SessionID string `json:"session_id"`
	Repo      string `json:"repo"`
	Issue     int    `json:"issue"`
	Title     string `json:"title"`
	Branch    string `json:"branch"`
	LeaseSecs int64  `json:"lease_seconds"`
}

// Next is claim_next's answer: a claim, or why there is none. SessionID is the session the call
// ran for: pass it on every later call of that session.
type Next struct {
	SessionID string `json:"session_id,omitempty"`
	Claim     *Claim `json:"claim,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// ClaimNext gives the agent's session the next eligible issue. sessionID may be empty: the call
// then registers a session for the agent (a session the owner started by hand). requestID is the
// caller's: a retry with it returns the first answer (DESIGN §2).
func (s *Service) ClaimNext(ctx context.Context, agent, sessionID, requestID string) (Next, error) {
	return s.ClaimNextWithin(ctx, agent, sessionID, requestID, nil)
}

// ClaimNextWithin is ClaimNext limited to what within lets the dispatcher start; nil: no
// limit.
func (s *Service) ClaimNextWithin(ctx context.Context, agent, sessionID, requestID string, within *Within) (Next, error) {
	var out Next
	err := s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return requests.Once(ctx, tx, requestID, agent, "claim_next", sessionID, &out, func() error {
			out = Next{}
			sid, created, err := s.session(ctx, tx, agent, sessionID)
			if err != nil {
				return err
			}
			c, why, err := s.claimNext(ctx, tx, agent, sid, within)
			if err != nil {
				return err
			}
			if c == nil {
				out.Reason = "nothing eligible: no issue in Todo that is unblocked, not human-only, not of Size L, not waiting " +
					"for a maintainer (needs-template, possible-duplicate), and yours or unassigned for the grace period"
				if why != "" {
					out.Reason = why
				}
				if created {
					// A session registered for this call only: it holds nothing, so it is not kept.
					_, err := tx.Exec(ctx, `delete from sessions where id = $1`, sid)
					return err
				}
				out.SessionID = sid
				return nil
			}
			out.SessionID, out.Claim = sid, c
			return nil
		})
	})
	return out, err
}

// session returns the session to claim for, and whether it was registered just now:
//   - the given one: it must be the agent's, running, and hold no open claim;
//   - with none given: the agent's idle session started by hand (running, holding no claim), so
//     that repeated calls do not pile up sessions; or else a new one.
func (s *Service) session(ctx context.Context, tx pgx.Tx, agent, sessionID string) (string, bool, error) {
	if sessionID == "" {
		var id string
		err := tx.QueryRow(ctx, `select s.id::text from sessions s
			 where s.agent = $1 and s.started_by = 'owner' and s.state = 'running'
			   and not exists (select 1 from claims c where c.session_id = s.id and c.closed_at is null)
			 order by s.created_at desc limit 1 for update skip locked`, agent).Scan(&id)
		if err == nil {
			return id, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", false, err
		}
		err = tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state, last_seen_at)
			select name, provider, 'owner', 'running', now() from agents where name = $1
			returning id::text`, agent).Scan(&id)
		return id, true, err
	}
	var owner, state string
	err := tx.QueryRow(ctx, `select agent, state from sessions where id::text = $1 for update`, sessionID).Scan(&owner, &state)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != agent) {
		return "", false, ErrNotYours
	}
	if err != nil {
		return "", false, err
	}
	if state != "running" && state != "starting" {
		return "", false, fmt.Errorf("%w: it has %s", ErrSessionEnded, state)
	}
	var holds bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from claims where session_id = $1 and closed_at is null)`, sessionID).Scan(&holds); err != nil {
		return "", false, err
	}
	if holds {
		return "", false, ErrSessionClaim
	}
	return sessionID, false, nil
}

type candidate struct {
	repo, nodeID, title, body string
	number                    int
	urgent                    bool
}

// gate is what the budget lets this call hand out (budget.Decision): routine and urgent work,
// and the provider whose preferred issues are left to it.
type gate struct {
	routine, urgent  bool
	prefersElsewhere *string
	within           *Within // the dispatcher's places; nil: every repository
}

var open = gate{routine: true, urgent: true}

// gate decides the budget for the agent's provider, in this transaction (DESIGN §2, §8); why
// says what holds work back, when something does.
func (s *Service) gate(ctx context.Context, tx pgx.Tx, agent string) (g gate, why string, err error) {
	if s.Budget == nil {
		return open, "", nil
	}
	var provider string
	if err := tx.QueryRow(ctx, `select provider from agents where name = $1`, agent).Scan(&provider); err != nil {
		return gate{}, "", err
	}
	d, err := s.Budget.Decide(ctx, tx, provider)
	if err != nil {
		return gate{}, "", err
	}
	g = gateOf(d)
	if !d.Routine && d.Urgent {
		d.Reason += "; only urgent work"
	}
	return g, d.Reason, nil
}

// gateOf is the budget's decision as candidates takes it.
func gateOf(d budget.Decision) gate {
	g := gate{routine: d.Routine, urgent: d.Urgent}
	if d.PrefersElsewhere != "" {
		g.prefersElsewhere = &d.PrefersElsewhere
	}
	return g
}

// UrgentWaiting says whether claim_next would hand the agent an urgent issue now, by its own
// rules (the budget's gate, the grace, the mirror's freshness, Prefers, the write scope), so
// that the dispatcher pauses routine work only for urgent work that can start. In the
// caller's transaction; it takes the provider's lock as claim_next does.
func (s *Service) UrgentWaiting(ctx context.Context, tx pgx.Tx, agent string) (bool, error) {
	repo, err := s.UrgentWaitingIn(ctx, tx, agent, nil)
	return repo != "", err
}

// UrgentWaitingIn is the repository of the urgent issue claim_next would hand the agent now,
// within the dispatcher's limit (nil: none), or "".
func (s *Service) UrgentWaitingIn(ctx context.Context, tx pgx.Tx, agent string, within *Within) (string, error) {
	g, _, err := s.gate(ctx, tx, agent)
	if err != nil || !g.urgent {
		return "", err
	}
	cands, err := s.candidates(ctx, tx, agent, 0, 50, nil, gate{urgent: true, prefersElsewhere: g.prefersElsewhere, within: within})
	if err != nil {
		return "", err
	}
	for _, c := range cands {
		if within == nil {
			return c.repo, nil
		}
		// Where it has a place, it must also be clear of running work, or it cannot start.
		if ok, err := clear(ctx, tx, c.repo, c.body, true); err != nil || ok {
			if err != nil {
				return "", err
			}
			return c.repo, nil
		}
	}
	return "", nil
}

// UrgentBody is the body of the urgent issue claim_next would hand the agent first in the
// repository (anywhere it may go), or "": what a paused routine session should be clear of.
func (s *Service) UrgentBody(ctx context.Context, tx pgx.Tx, agent, repo string) (string, error) {
	g, _, err := s.gate(ctx, tx, agent)
	if err != nil || !g.urgent {
		return "", err
	}
	cands, err := s.candidates(ctx, tx, agent, 0, 1, nil, gate{urgent: true, prefersElsewhere: g.prefersElsewhere,
		within: &Within{Repos: []string{repo}}})
	if err != nil || len(cands) == 0 {
		return "", err
	}
	return cands[0].body, nil
}

// claimNext picks the candidates in order and inserts a claim for the first one no one else
// holds. The unique index decides a race: a loser's insert returns no row and it tries the next.
// Candidates come in pages, so a call that loses many races still reaches the ones left. Without
// a claim, why is the budget's reason when the budget held work back.
func (s *Service) claimNext(ctx context.Context, tx pgx.Tx, agent, sessionID string, within *Within) (*Claim, string, error) {
	g, why, err := s.gate(ctx, tx, agent)
	if err != nil || (!g.routine && !g.urgent) {
		return nil, why, err
	}
	g.within = within
	const page = 50
	for offset := 0; ; offset += page {
		cands, err := s.candidates(ctx, tx, agent, offset, page, nil, g)
		if err != nil {
			return nil, "", err
		}
		for _, c := range cands {
			claim, err := s.tryClaim(ctx, tx, agent, sessionID, c, g)
			if err != nil || claim != nil {
				return claim, "", err
			}
		}
		if len(cands) < page {
			if why == "" && g.prefersElsewhere != nil {
				why = "nothing eligible: no issue in Todo that is unblocked, not human-only, not of Size L, not waiting for a " +
					"maintainer (needs-template, possible-duplicate), and yours or unassigned for the " +
					"grace period (issues that prefer " + *g.prefersElsewhere + " are left to it while it has budget)"
			}
			return nil, why, nil
		}
	}
}

// handMadeSQL says the issue i was not made through intake (submit_task). For such an issue the
// form's text is all there is; intake turns Who into the label, which the owner may then change,
// so its text is not read for it. (Blockers are read from every issue's text: IssueBlockersSQL.)
const handMadeSQL = `not exists (select 1 from intake n where n.repo = i.repo and n.issue_number = i.number)`

// HumanOnlySQL says the issue i, made by hand, answers the form's "Who" with "human only" (in any
// case): the answer under the last "### Who" heading at the start of a line (an example quoted
// earlier does not count; an empty answer, "_No response_", is no restriction).
const HumanOnlySQL = `(` + handMadeSQL + ` and coalesce((select lower(btrim(substring(m[1] from '[^ \t\r\n][^\n]*'), E' \t\r'))
	from regexp_matches(i.body, '^### Who[ \t\r]*(?:\n|$)(` + sectionLines + `)', 'gn')
	with ordinality r(m, k) order by k desc limit 1), '') = 'human only')`

// sectionLines is a form section's text after its heading: every line up to the next "###"
// heading (none, for an empty section); its answer is its first line that is not blank.
const sectionLines = `(?:(?!###)[^\n]*(?:\n|$))*`

// HeldByForm says why the form keeps an issue from being claimed, or "": Size L, a label that
// waits for a maintainer, an open blocker, or (made by hand) its text's "Who". /ready asks it, so
// it never promises what claim_next will refuse.
func HeldByForm(ctx context.Context, tx pgx.Tx, board, repo string, issue int) (string, error) {
	var large, dup, human, blocked bool
	err := tx.QueryRow(ctx, `select coalesce((select b.fields->'Size'->>'Name' from board_items b
	           where b.board = $3 and b.repo = i.repo and b.number = i.number), '') = 'L',
	       'possible-duplicate' = any(i.labels), `+HumanOnlySQL+`, exists (`+OpenBlockersSQL+`)
	  from issues i where i.repo = $1 and i.number = $2`, repo, issue, board).Scan(&large, &dup, &human, &blocked)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case large:
		return "it is Size L: split it into sub-issues, which are taken", nil
	case dup:
		return "it may be a duplicate (`possible-duplicate`): `/dup-ok` or `/dup-of #n` first", nil
	case human:
		return "its text answers Who with \"human only\"", nil
	case blocked:
		return "its \"Blocked by\" (text or link) names an issue that is not known to be closed", nil
	}
	return "", nil
}

// approvedSQL says the Todo the board shows for an issue (i, its board item b) has the owner's
// approval (/ready, submit_task's ready), given after the issue's last release. A mark counts
// for one move, named by its outbox_key:
//   - the move its own Status write made: the board's last Status change is that write's (between
//     the mark and shortly after the write was delivered; a later move by hand is not). Known
//     limit: a move by hand within two minutes after the approved one was delivered still counts
//     as approved;
//   - or, for an issue already in Todo when it was approved, the Status change the mirror showed
//     then (seenKeySQL), without a write of its own (MarkReadyInTodo).
const approvedSQL = `exists (select 1 from ready_marks m
	 where m.repo = i.repo and m.issue = i.number
	   and m.at > coalesce((select max(r.closed_at) from claims r where r.repo = i.repo and r.issue = i.number), '-infinity')
	   and (m.outbox_key = ` + seenKeySQL + `
	        or exists (select 1 from outbox o where o.idem_key = m.outbox_key and o.state = 'done'
	             and not coalesce((o.result->>'superseded')::bool, false) -- sent, not overtaken
	             and (b.fields->'Status'->>'UpdatedAt')::timestamptz >= m.at - interval '1 minute'
	             and (b.fields->'Status'->>'UpdatedAt')::timestamptz <= o.done_at + interval '2 minutes')))`

// seenKeySQL names the Status change a board item (b) shows, as a ready mark's outbox_key.
const seenKeySQL = `'seen:' || (b.fields->'Status'->>'UpdatedAt')`

// readySQL says an issue (i, its board item b) skips the grace: its Todo is approved
// (approvedSQL), and everything the coordinator writes on the issue is delivered and mirrored
// (intake's labels such as who:human-only, its blocker links), so nothing is handed out before
// its restrictions show.
const readySQL = approvedSQL + `
	   and not exists (select 1 from outbox p where p.order_key = i.repo || '#' || i.number and p.state in ('pending', 'inflight'))
	   and i.updated_at >= (select max(d.done_at) from outbox d where d.order_key = i.repo || '#' || i.number
	                           and d.state = 'done') - interval '5 seconds'
	   and not exists (select 1 from intake n where n.repo = i.repo and n.issue_number = i.number
	                     and (not n.followups_enqueued or exists (select 1 from intake_edges e where e.request_id = n.request_id)))`

// MarkReady records the owner's approval of an issue for Todo, bound to the Status write
// just enqueued for it in this transaction (the last one of the issue).
func MarkReady(ctx context.Context, tx pgx.Tx, repo string, issue int, via, ref string) error {
	_, err := tx.Exec(ctx, `insert into ready_marks (repo, issue, via, ref, outbox_key)
		select $1, $2, $3, $4, idem_key from outbox where order_key = $5 and field = 'board:Status'
		 order by id desc limit 1`, repo, issue, via, ref, fmt.Sprintf("%s#%d", repo, issue))
	return err
}

// MarkReadyInTodo records the owner's approval of an issue the mirrored board already shows in
// Todo, with no write: it counts for that Status change (approvedSQL). An earlier write of Todo
// may still be on its way to the board and change the Status again, so the approval is bound to
// the issue's last Status write too, if that one sets Todo; a write the board showed long ago
// matches no later change.
func MarkReadyInTodo(ctx context.Context, tx pgx.Tx, board, repo string, issue int, via, ref string) error {
	if _, err := tx.Exec(ctx, `insert into ready_marks (repo, issue, via, ref, outbox_key)
		select b.repo, b.number, $4, $5, `+seenKeySQL+` from board_items b
		 where b.board = $1 and b.repo = $2 and b.number = $3`, board, repo, issue, via, ref); err != nil {
		return err
	}
	// A time of its own: marks of an issue are told apart by it.
	_, err := tx.Exec(ctx, `insert into ready_marks (repo, issue, at, via, ref, outbox_key)
		select $1, $2, clock_timestamp(), $3, $4, w.idem_key
		  from (select idem_key, payload from outbox where order_key = $5 and field = 'board:Status'
		         order by id desc limit 1) w
		 where w.payload->'args'->>'option_name' = 'Todo'`, repo, issue, via, ref, fmt.Sprintf("%s#%d", repo, issue))
	return err
}

// Approved says whether the Todo the board shows for an issue already has the owner's approval.
func Approved(ctx context.Context, tx pgx.Tx, board, repo string, issue int) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `select exists (select 1 from issues i
		  join board_items b on b.board = $1 and b.repo = i.repo and b.number = i.number
		 where i.repo = $2 and i.number = $3 and `+approvedSQL+`)`, board, repo, issue).Scan(&yes)
	return yes, err
}

// ApprovalOnItsWay says whether an approved move of an issue to Todo is still to show on the
// board: a mark newer than the board's last Status change, whose write is neither dead nor
// overtaken, nor delivered before that change. Writing Status again then would overtake that write, and the approval with it.
func ApprovalOnItsWay(ctx context.Context, tx pgx.Tx, board, repo string, issue int) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `with shown as (select coalesce((select (b.fields->'Status'->>'UpdatedAt')::timestamptz
		        from board_items b where b.board = $1 and b.repo = $2 and b.number = $3), '-infinity') as at)
		select exists (select 1 from shown, ready_marks m
		  join outbox o on o.idem_key = m.outbox_key and o.state <> 'dead'
		       and not coalesce((o.result->>'superseded')::bool, false)
		 where m.repo = $2 and m.issue = $3 and m.at > shown.at
		   and coalesce(o.done_at, 'infinity') > shown.at)`,
		board, repo, issue).Scan(&yes)
	return yes, err
}

// Hold is why claim_next does not hand an issue to an agent now.
type Hold string

// The holds claim_next's own conditions give. The dispatcher adds its own (places, Touches).
const (
	HoldBlocked   Hold = "blocked"
	HoldHumanOnly Hold = "human-only"
	HoldSizeL     Hold = "size L"
	HoldTemplate  Hold = "needs template"
	HoldDuplicate Hold = "possible duplicate"
	HoldSweep     Hold = "another refactor first"
	HoldMirror    Hold = "mirror stale"
	HoldAssigned  Hold = "assigned elsewhere"
	HoldPrefers   Hold = "prefers the other provider"
	HoldGrace     Hold = "grace period"
	HoldBudget    Hold = "budget"
	// HoldAgent is Queue's alone: an agent the store does not know cannot claim.
	HoldAgent Hold = "worker agent not registered"
)

// ownersSQL is the issue's owner labels. The neutral label of public claims, $13, is nobody's: a
// claim leaves it behind when the owner's edit ends it, and no agent is named by it.
const ownersSQL = `(select array_agg(l) from unnest(i.labels) l where l like 'owner:%' and l <> $13)`

// mineSQL says the agent's own label is the issue's only owner label.
const mineSQL = ownersSQL + ` is not distinct from array['owner:' || $2]`

// releasedSQL says the issue had a claim closed within the grace (of the agent $2, with by).
func releasedSQL(by string) string {
	return `exists (select 1 from claims r where r.repo = i.repo and r.issue = i.number ` + by + `
		and r.closed_at > now() - make_interval(secs => $3))`
}

// conditions are what an open, unclaimed issue in Todo must meet to be handed out, each with the
// hold it is when it is not met. This one list decides for claim_next and explains for Queue.
var conditions = []struct {
	hold Hold
	sql  string
}{
	{HoldBlocked, `not ('blocked' = any(i.labels)) and not exists (` + OpenBlockersSQL + `)`},
	// an issue made by hand is held to the form as one made through intake: never Size L
	// (it is split), never while a maintainer has to look at its form or a possible
	// duplicate, and its own "Who" answer counts, not only the label that intake makes of it
	{HoldHumanOnly, `not ('who:human-only' = any(i.labels)) and not ` + HumanOnlySQL},
	{HoldSizeL, `coalesce(b.fields->'Size'->>'Name', '') <> 'L'`},
	{HoldTemplate, `not ('needs-template' = any(i.labels))`},
	{HoldDuplicate, `not ('possible-duplicate' = any(i.labels))`},
	// one refactor of the weekly sweep in progress per repository
	{HoldSweep, `not (position('Refactor sweep fingerprint: ' in i.body) > 0 and exists (
		select 1 from claims r join issues ri on ri.repo = r.repo and ri.number = r.issue
		 where r.repo = i.repo and r.closed_at is null and position('Refactor sweep fingerprint: ' in ri.body) > 0))`},
	{HoldMirror, `$6::float8 = 0 or (select count(*) = 3 from cursors k where k.repo = i.repo
		and k.stream in ('issues', 'comments', 'pulls') and k.updated_at >= now() - make_interval(secs => $6))`},
	{HoldAssigned, ownersSQL + ` is null or ` + mineSQL},
	// Prefers: the form's own field, the last "### Prefers" heading at the start of a line with
	// its answer alone on a line below (an example quoted earlier in the body does not count);
	// none or another answer is "any". The owner's assignment goes before it.
	{HoldPrefers, mineSQL + ` or $11::text is null
		or coalesce((select m[1] from regexp_matches(i.body,
		      '^### Prefers[ \t\r]*\n(?:[ \t\r]*\n)*[ \t]*(any|claude|codex)[ \t\r]*$', 'gn')
		      with ordinality r(m, k) order by k desc limit 1), 'any') <> $11`},
	// the agent's own assignment: not merely the label of the agent's own claim, released within
	// the grace, still on its way off; nobody's: left alone for the grace, since its Status
	// changed and since the last release (the board shows a release only after the outbox
	// delivered it), or approved by the owner for Todo: no grace (readySQL)
	{HoldGrace, `case when ` + mineSQL + ` then not ` + releasedSQL("and r.agent = $2") + `
		else ((b.fields->'Status'->>'UpdatedAt')::timestamptz < now() - make_interval(secs => $3)
		      and not ` + releasedSQL("") + `) or ` + readySQL + ` end`},
	{HoldBudget, `case when 'urgent' = any(i.labels) then $10::bool else $9::bool end`},
}

// todoSQL selects columns of the open, unclaimed issues in Todo that the write scope allows
// (nothing outside it is handed out) and that match filter, in order.
func todoSQL(columns, filter, order string) string {
	return `select ` + columns + `
		  from issues i
		  join board_items b on b.board = $1 and b.repo = i.repo and b.number = i.number
		 where i.state = 'open' and not i.is_pr
		   and ($7::text is null or (i.repo = $7 and i.number = $8))
		   and ($12::text[] is null or lower(i.repo) = any($12)) -- the dispatcher's places
		   and b.fields->'Status'->>'Name' = 'Todo'
		   and not exists (select 1 from claims c where c.repo = i.repo and c.issue = i.number and c.closed_at is null)
		   and ` + store.WriteAllowedSQL("i.repo", "i.number") + filter + `
		 order by ('urgent' = any(i.labels)) desc, ` + order + `b.position, i.created_at, i.repo, i.number
		 offset $4 limit $5`
}

// todoArgs are todoSQL's parameters.
func (s *Service) todoArgs(agent string, offset int, limit *int, only *candidate, g gate) []any {
	var onlyRepo *string
	var onlyNumber int
	var repos []string // nil: every repository
	if g.within != nil {
		repos = []string{}
		for _, r := range g.within.Repos {
			repos = append(repos, strings.ToLower(r))
		}
	}
	if only != nil {
		onlyRepo, onlyNumber = &only.repo, only.number
	}
	return []any{s.boardKey(), agent, s.grace().Seconds(), offset, limit, s.Fresh.Seconds(), onlyRepo, onlyNumber,
		g.routine, g.urgent, g.prefersElsewhere, repos, s.neutralLabel()}
}

// candidates is one page of the eligible issues, in order. An issue is the
// agent's own when its only `owner:*` label is the agent's; two owner labels mean nobody's (the
// owner is asked to keep one, DESIGN §1, by reconcile).
// With only set, it is that one issue if it is (still) eligible. The gate leaves out routine or
// urgent work the budget holds back, and an unassigned issue that prefers the other provider while
// that provider still has budget.
func (s *Service) candidates(ctx context.Context, tx pgx.Tx, agent string, offset, limit int, only *candidate, g gate) ([]candidate, error) {
	var filter strings.Builder
	for _, c := range conditions {
		filter.WriteString("\n and (" + c.sql + ")")
	}
	rows, err := tx.Query(ctx, todoSQL(`i.repo, i.number, i.node_id, i.title, coalesce(i.body, ''), 'urgent' = any(i.labels)`, filter.String(),
		`(('owner:' || $2) = any(i.labels)) desc, `), s.todoArgs(agent, offset, &limit, only, g)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		return c, r.Scan(&c.repo, &c.number, &c.nodeID, &c.title, &c.body, &c.urgent)
	})
}

// Queued is an issue waiting in Todo, and why claim_next would not hand it to the agent now
// ("": it would, as far as claim_next's conditions go).
type Queued struct {
	Repo   string
	Issue  int
	Title  string
	Body   string
	Urgent bool
	Hold   Hold
}

// Queue is every open, unclaimed issue in Todo that the coordinator writes, urgent first and then
// in board order, each with the first condition it does not meet for the agent. It only reads, so
// it may run in a read-only transaction. An agent of "" is judged by no budget.
func (s *Service) Queue(ctx context.Context, tx pgx.Tx, agent string) ([]Queued, error) {
	g := open
	unknown := false
	if agent != "" {
		var provider string
		switch err := tx.QueryRow(ctx, `select provider from agents where name = $1`, agent).Scan(&provider); {
		case errors.Is(err, pgx.ErrNoRows):
			unknown = true
		case err != nil:
			return nil, err
		case s.Budget != nil:
			d, err := s.Budget.Peek(ctx, tx, provider)
			if err != nil {
				return nil, err
			}
			g = gateOf(d)
		}
	}
	var hold strings.Builder
	hold.WriteString("case")
	for _, c := range conditions {
		fmt.Fprintf(&hold, "\n when (%s) is not true then '%s'", c.sql, c.hold)
	}
	hold.WriteString("\n else '' end")
	rows, err := tx.Query(ctx, todoSQL(`i.repo, i.number, i.title, coalesce(i.body, ''), 'urgent' = any(i.labels), `+hold.String(), "", ""),
		s.todoArgs(agent, 0, nil, nil, g)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Queued, error) {
		var q Queued
		err := r.Scan(&q.Repo, &q.Issue, &q.Title, &q.Body, &q.Urgent, &q.Hold)
		if unknown && q.Hold == "" {
			q.Hold = HoldAgent
		}
		return q, err
	})
}

// tryClaim inserts the claim for c unless an open claim exists (nil, nil then).
func (s *Service) tryClaim(ctx context.Context, tx pgx.Tx, agent, sessionID string, c candidate, g gate) (*Claim, error) {
	// A PR handler may hold this issue while waiting on a session already locked by
	// claim_next. Never wait in the reverse order: skip busy candidates.
	var locked bool
	if err := tx.QueryRow(ctx, `select pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("claim-issue:%s#%d", c.repo, c.number)).Scan(&locked); err != nil {
		return nil, err
	}
	if !locked {
		return nil, nil
	}
	// The candidate was read before; the poller may have changed the issue or its board item
	// since. Wait for any mirror write of them to end, then decide again, with the same rules, on
	// the rows as they are now (a new statement, so a fresh snapshot).
	// A refactor of the weekly sweep: one in progress per repository, so two claims of
	// two of them wait for each other here, and the recheck below sees the first.
	if strings.Contains(c.body, "Refactor sweep fingerprint: ") {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, "claim-sweep:"+c.repo); err != nil {
			return nil, err
		}
	}
	if s.beforeRecheck != nil {
		s.beforeRecheck()
	}
	if _, err := tx.Exec(ctx, `select 1 from issues i join board_items b on b.board = $3 and b.repo = i.repo and b.number = i.number
		where i.repo = $1 and i.number = $2 for share of i, b`, c.repo, c.number, s.boardKey()); err != nil {
		return nil, err
	}
	still, err := s.candidates(ctx, tx, agent, 0, 1, &c, g)
	if err != nil || len(still) == 0 {
		return nil, err
	}
	// The dispatcher's: never beside running work it may collide with, by the issue as it
	// is now (locked above).
	if g.within != nil {
		if ok, err := clear(ctx, tx, c.repo, still[0].body, still[0].urgent); err != nil || !ok {
			return nil, err
		}
	}
	claim := Claim{SessionID: sessionID, Repo: c.repo, Issue: c.number, Title: c.title,
		LeaseSecs: int64(s.lease().Seconds())}
	err = tx.QueryRow(ctx, `
		insert into claims (repo, issue, agent, session_id, state, lease_until)
		values ($1, $2, $3, $4, 'working', now() + make_interval(secs => $5))
		on conflict (repo, issue) where closed_at is null do nothing
		returning id::text, fence`, c.repo, c.number, agent, sessionID, s.lease().Seconds()).
		Scan(&claim.ID, &claim.Fence)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	claim.Branch = branchName(c.number, c.title, claim.Fence, claim.ID)
	if _, err := tx.Exec(ctx, `update claims set branch=$2 where id=$1::uuid`, claim.ID, claim.Branch); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `update sessions set repo = $2, issue = $3, last_seen_at = now() where id = $1`,
		sessionID, c.repo, c.number); err != nil {
		return nil, err
	}
	if err := s.enqueueClaimed(ctx, tx, agent, claim, c.nodeID); err != nil {
		return nil, err
	}
	return &claim, nil
}

func (s *Service) enqueueClaimed(ctx context.Context, tx pgx.Tx, agent string, c Claim, nodeID string) error {
	status, err := s.statusWrite(c.Repo, c.Issue, nodeID, "In Progress")
	if err != nil {
		return err
	}
	writes := []outbox.Write{
		// Only the agent's own label: another owner label (the owner's) is not this write's to
		// remove; two owners are reconcile's case (DESIGN §1).
		outbox.Write{Repo: c.Repo, Issue: c.Issue, Payload: outbox.Label{Name: s.OwnerLabel(c.Repo, agent), Present: true}},
		status,
		outbox.Write{Repo: c.Repo, Issue: c.Issue, Key: "claim:" + c.ID + ":claimed",
			Payload: outbox.Comment{Body: s.claimedComment(c.Repo, agent)}},
		outbox.Write{Repo: c.Repo, Issue: c.Issue, Key: "claim:" + c.ID + ":branch",
			Payload: outbox.LinkedBranch{IssueNodeID: nodeID, Name: c.Branch}},
	}
	if own := "owner:" + agent; s.OwnerLabel(c.Repo, agent) != own {
		// In a public repository the neutral label takes the place of the agent's own, which the
		// owner's /assign may have put on: an issue keeps one owner label.
		writes = append(writes, outbox.Write{Repo: c.Repo, Issue: c.Issue, Payload: outbox.Label{Name: own, Present: false}})
	}
	return outbox.Enqueue(ctx, tx, writes...)
}

// IsPublic says whether repo is public: what the coordinator posts there is for everyone, so it
// names no agent, error detail or configured number. Every module that comments asks this.
func (s *Service) IsPublic(repo string) bool {
	return s != nil && s.Public != nil && s.Public(repo)
}

// OwnerLabel is the label a claim of agent puts on its issue: `owner:<agent>`, or in a public
// repository the neutral PublicOwnerLabel. Everything that writes or checks a claim's label asks
// this.
func (s *Service) OwnerLabel(repo, agent string) string {
	if !s.IsPublic(repo) {
		return "owner:" + agent
	}
	return s.neutralLabel()
}

// NeutralLabel is the owner label of public claims. Except as a public claim's own, it is no
// owner: claim_next, reconcile and its two-owners check all leave it out.
func (s *Service) NeutralLabel() string { return s.neutralLabel() }

// neutralLabel is the owner label of public claims.
func (s *Service) neutralLabel() string {
	if s != nil && s.PublicOwnerLabel != "" {
		return s.PublicOwnerLabel
	}
	return "owner:agent"
}

// Who names an agent in a comment: by name, or "the agent" in a public repository.
func (s *Service) Who(repo, agent string) string {
	if s.IsPublic(repo) {
		return "the agent"
	}
	return agent
}

// claimedComment is the comment a claim posts.
func (s *Service) claimedComment(repo, agent string) string {
	if s.IsPublic(repo) {
		return "Claimed: work on this issue has started."
	}
	return "Claimed by " + agent
}

// repoOf is a claim's repository.
func repoOf(ctx context.Context, tx pgx.Tx, claimID string) (string, error) {
	var repo string
	err := tx.QueryRow(ctx, `select repo from claims where id = $1::uuid`, claimID).Scan(&repo)
	return repo, err
}

// StatusWrite is the outbox write that sets the issue's Status on the board (the owner's
// commands).
func (s *Service) StatusWrite(repo string, issue int, nodeID, option string) (outbox.Write, error) {
	return s.statusWrite(repo, issue, nodeID, option)
}

func (s *Service) statusWrite(repo string, issue int, nodeID, option string) (outbox.Write, error) {
	opt, err := s.Board.Status.Option(option)
	if err != nil {
		return outbox.Write{}, err
	}
	return outbox.Write{Repo: repo, Issue: issue, Payload: outbox.BoardField{Project: s.Board.ProjectID,
		ContentID: nodeID, FieldID: s.Board.Status.ID, FieldName: "Status", OptionID: opt, OptionName: option}}, nil
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// branchName includes the claim's fence and 12 hex characters (48 bits) of its id, so a released
// claim cannot impersonate its successor, even when a lossy failover hands out a fence number
// again: two claims of one issue would then also need ids agreeing in 48 random bits (DESIGN §2).
func branchName(n int, title string, fence int64, claimID string) string {
	id := strings.ReplaceAll(claimID, "-", "")
	id = id[:min(12, len(id))]
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	if slug == "" {
		return fmt.Sprintf("%d-f%d-%s", n, fence, id)
	}
	return fmt.Sprintf("%d-%s-f%d-%s", n, slug, fence, id)
}

// Heartbeat renews the claim's lease. A claim that is no longer the session's (released, expired,
// or taken by another after it) is refused, never resurrected: ErrReleased. Heartbeats carry no
// request id: they are idempotent.
func (s *Service) Heartbeat(ctx context.Context, agent, claimID string, fence int64) (Beat, error) {
	var b Beat
	err := s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		sid, err := s.fenced(ctx, tx, agent, claimID, fence)
		if err != nil {
			return err
		}
		b = Beat{LeaseSeconds: int64(s.lease().Seconds())}
		var tokens *int64
		var wrapUp *time.Time
		if err := tx.QueryRow(ctx, `select tokens, wrap_up_at from claims where id = $1::uuid`, claimID).Scan(&tokens, &wrapUp); err != nil {
			return err
		}
		if wrapUp != nil {
			used := int64(0)
			if tokens != nil {
				used = *tokens
			}
			b.WrapUp = fmt.Sprintf("Token ceiling reached (%d tokens): wrap up now. Push what you have and open the "+
				"pull request, or release the issue with what is left in the reason; the claim is stopped soon.", used)
		}
		if sid == "" {
			return nil
		}
		_, err = tx.Exec(ctx, `update sessions set last_seen_at = now() where id = $1`, sid)
		return err
	})
	return b, err
}

// Beat is a heartbeat's answer: the lease, and WrapUp when the claim's sessions reached their
// token ceiling: the session is to finish now.
type Beat struct {
	LeaseSeconds int64
	WrapUp       string
}

// fenced renews the lease of the claim if, and only if, the token is the claim's current one and
// its lease has not run out (DESIGN §2); it returns the claim's session.
func (s *Service) fenced(ctx context.Context, tx pgx.Tx, agent, claimID string, fence int64) (string, error) {
	var sid *string
	err := tx.QueryRow(ctx, `
		update claims set lease_until = now() + make_interval(secs => $4)
		 where id = $1::uuid and fence = $2 and agent = $3 and closed_at is null and state = 'working'
		   and lease_until > now() and paused_at is null -- paused for urgent work: its session is being ended
		returning session_id::text`, claimID, fence, agent, s.lease().Seconds()).Scan(&sid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrReleased
	}
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "22P02" { // not a uuid
			return "", ErrReleased
		}
		return "", err
	}
	if sid == nil {
		return "", nil
	}
	return *sid, nil
}

// Release gives the issue back: the claim closes, `owner:*` goes, Status returns to Todo, and a
// comment says so.
func (s *Service) Release(ctx context.Context, agent, claimID string, fence int64, requestID, why string) error {
	var done struct{}
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return requests.Once(ctx, tx, requestID, agent, "release", fmt.Sprint(claimID, fence, why), &done, func() error {
			if _, err := s.fenced(ctx, tx, agent, claimID, fence); err != nil {
				return err
			}
			repo, err := repoOf(ctx, tx, claimID)
			if err != nil {
				return err
			}
			return s.close(ctx, tx, claimID, "released", "Released by "+s.Who(repo, agent)+reasonSuffix(why))
		})
	})
}

func reasonSuffix(why string) string {
	if why = strings.TrimSpace(why); why == "" {
		return ""
	}
	return ": " + why
}

// close ends an open claim and enqueues the writes that give the issue back.
func (s *Service) close(ctx context.Context, tx pgx.Tx, claimID, reason, comment string) error {
	var repo, agent, state string
	var issue int
	err := tx.QueryRow(ctx, `
		update claims set closed_at = now(), close_reason = $2, lease_until = null, changes_requested = false
		 where id = $1::uuid and closed_at is null
		returning repo, issue, agent, state`, claimID, reason).Scan(&repo, &issue, &agent, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReleased
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update sessions set repo = null, issue = null
		where id = (select session_id from claims where id = $1::uuid)`, claimID); err != nil {
		return err
	}
	// `changes-requested` belonged to the claim's review round: it goes with a claim that was in
	// review, and only then (on a working claim it is the owner's label, waiting for the review).
	if state == "review" {
		if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue,
			Payload: outbox.Label{Name: "changes-requested", Present: false}}); err != nil {
			return err
		}
	}
	var nodeID string
	err = tx.QueryRow(ctx, `select node_id from issues where repo = $1 and number = $2 and state = 'open'`, repo, issue).Scan(&nodeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the issue is gone or closed: nothing to give back on GitHub
	}
	if err != nil {
		return err
	}
	status, err := s.statusWrite(repo, issue, nodeID, "Todo")
	if err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx,
		outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: s.OwnerLabel(repo, agent), Present: false}},
		status,
		outbox.Write{Repo: repo, Issue: issue, Key: "claim:" + claimID + ":" + reason, Payload: outbox.Comment{Body: comment}},
	)
}

// CloseForEvent closes an open claim because of something that happened outside the session —
// the owner took the issue back (reconcile, DESIGN §1), a PR merged — in the caller's transaction.
// There is no fencing token, since the session is not the actor; the claim must still be open (a
// closed one gives ErrReleased). When endSession is set, the claim's session ends too, and the
// dispatcher stops its process. The issue is given back the same way as on a release.
func (s *Service) CloseForEvent(ctx context.Context, tx pgx.Tx, claimID, reason, comment string, endSession bool) error {
	var sessionID *string
	if err := tx.QueryRow(ctx, `select session_id::text from claims where id = $1::uuid and closed_at is null for update`,
		claimID).Scan(&sessionID); errors.Is(err, pgx.ErrNoRows) {
		return ErrReleased
	} else if err != nil {
		return err
	}
	if err := s.close(ctx, tx, claimID, reason, comment); err != nil {
		return err
	}
	if endSession && sessionID != nil {
		_, err := tx.Exec(ctx, `update sessions set state = 'ended', ended_at = now(), end_reason = $2
			where id = $1::uuid and ended_at is null`, *sessionID, reason)
		return err
	}
	return nil
}

// CloseForOwnerEdit closes an open claim because the owner took the issue back in the browser
// (reconcile, DESIGN §1, rule 2), in the caller's transaction, and ends its session. Unlike a
// release it gives nothing back on GitHub: the owner's edit is the new value of the field, and the
// owner's labels and Status stand; only a comment says what happened. A closed claim gives
// ErrReleased.
func (s *Service) CloseForOwnerEdit(ctx context.Context, tx pgx.Tx, claimID, comment string) error {
	var repo, state string
	var issue int
	var sessionID *string
	err := tx.QueryRow(ctx, `
		update claims set closed_at = now(), close_reason = 'owner-edit', lease_until = null, changes_requested = false
		 where id = $1::uuid and closed_at is null
		returning repo, issue, session_id::text, state`, claimID).Scan(&repo, &issue, &sessionID, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReleased
	}
	if err != nil {
		return err
	}
	if sessionID != nil {
		if _, err := tx.Exec(ctx, `update sessions set state = 'ended', ended_at = now(), end_reason = 'owner-edit',
			repo = null, issue = null where id = $1::uuid and ended_at is null`, *sessionID); err != nil {
			return err
		}
	}
	writes := []outbox.Write{{Repo: repo, Issue: issue, Key: "claim:" + claimID + ":owner-edit",
		Payload: outbox.Comment{Body: comment}}}
	if state == "review" {
		// The review round ends with the claim: its `changes-requested` goes, so a later claim does
		// not start its own review flagged (DESIGN §1). The owner's labels and Status stay.
		writes = append(writes, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "changes-requested", Present: false}})
	}
	return outbox.Enqueue(ctx, tx, writes...)
}

// EndSession ends the agent's session. If the session holds a claim it is working on, the call
// must present that claim's token (claim id and fence), like every action on a claim (DESIGN §2):
//   - a valid token with a live lease: the claim is released (its issue goes back) and the session ends;
//   - a valid token whose lease ran out: the session ends, the claim is left to the release sweep;
//   - any other token: refused, nothing changes (a late request from an earlier claim of the same
//     session cannot end the current one).
//
// A session without a working claim (none yet, or one in review) ends on its id alone.
func (s *Service) EndSession(ctx context.Context, agent, sessionID, claimID string, fence int64, requestID string) error {
	var done struct{}
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return requests.Once(ctx, tx, requestID, agent, "end_session", fmt.Sprint(sessionID, claimID, fence), &done, func() error {
			var owner string
			err := tx.QueryRow(ctx, `select agent from sessions where id::text = $1 and ended_at is null for update`, sessionID).Scan(&owner)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != agent) {
				return ErrNotYours
			}
			if err != nil {
				return err
			}
			var current struct {
				id    string
				fence int64
				live  bool
			}
			// A claim paused for urgent work is not the ending session's to release.
			err = tx.QueryRow(ctx, `select id::text, fence, lease_until > now() from claims
				where session_id = $1 and closed_at is null and state = 'working' and paused_at is null for update`, sessionID).
				Scan(&current.id, &current.fence, &current.live)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				// No working claim: the session ends on its id.
			case err != nil:
				return err
			case current.id != claimID || current.fence != fence:
				return ErrReleased
			case current.live:
				repo, err := repoOf(ctx, tx, current.id)
				if err != nil {
					return err
				}
				if err := s.close(ctx, tx, current.id, "session-ended", "The session of "+s.Who(repo, agent)+" ended; released"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(ctx, `update sessions set state = 'ended', ended_at = now(), end_reason = 'ended by the agent' where id = $1`, sessionID)
			return err
		})
	})
}
