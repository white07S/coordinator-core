package status

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// gateStale: a recorded merge gate older than this says nothing (nobody has read it since).
const gateStale = 15 * time.Minute

// Machine is the machine's cap on dispatcher sessions, and how many hold a place under it.
type Machine struct {
	Sessions int `json:"sessions"`
	Max      int `json:"max_sessions"`
}

// Lane is one written repository: its places and its work, left to right.
type Lane struct {
	Repo    string           `json:"repo"`
	Places  []dispatch.Place `json:"places"`
	Queue   []Waiting        `json:"queue"`
	Working []Work           `json:"working"`
	Review  []Pull           `json:"review"`
	Ready   []Pull           `json:"ready"` // their merge gate passes
	Landed  []Landed         `json:"landed"`
}

// Waiting is an issue in Todo, and the dispatcher's reason it waits ("": it may start).
type Waiting struct {
	Issue  int    `json:"issue"`
	Title  string `json:"title"`
	Urgent bool   `json:"urgent"`
	Wait   string `json:"wait"`
}

// Work is a claim an agent works on: new work, or a round fixing its pull request.
type Work struct {
	Issue    int       `json:"issue"`
	Title    string    `json:"title"`
	Agent    string    `json:"agent"`
	Model    *string   `json:"model"`
	OpenedAt time.Time `json:"opened_at"`
	Pull     *int      `json:"pull"`   // set in a fix round
	Paused   bool      `json:"paused"` // made way for urgent work
}

// Pull is a claim's pull request in review.
type Pull struct {
	Issue    int     `json:"issue"`
	Title    string  `json:"title"`
	Pull     *int    `json:"pull"` // nil: waiting for a maintainer's push
	Round    int     `json:"round"`
	Rounds   int     `json:"max_rounds"`
	Reviewer *string `json:"reviewer"`
	Model    *string `json:"model"`
	Findings int     `json:"open_findings"` // blocking, not yet settled
	Checks   string  `json:"checks"`        // as the merge gate read them; "": not known
	Conflict bool    `json:"conflict"`      // with its base
}

// Landed is a pull request merged today (UTC).
type Landed struct {
	Pull     int       `json:"pull"`
	Title    string    `json:"title"`
	MergedAt time.Time `json:"merged_at"`
}

// readLanes fills the lanes and the machine's places. The queue's reasons and the places are the
// dispatcher's own (dispatch.Queue, dispatch.Usage).
func readLanes(ctx context.Context, tx pgx.Tx, in Inputs, snap *Snapshot) error {
	snap.Lanes = []Lane{}
	d := in.Dispatch
	if d == nil {
		return nil
	}
	snap.Machine.Max = d.Places.Machine()
	if err := tx.QueryRow(ctx, `select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`).
		Scan(&snap.Machine.Sessions); err != nil {
		return err
	}
	places, err := d.Usage(ctx, tx)
	if err != nil {
		return err
	}
	lanes := map[string]*Lane{} // by lower-case name: GitHub's names are case-insensitive
	for _, repo := range slices.Sorted(maps.Keys(places)) {
		snap.Lanes = append(snap.Lanes, Lane{Repo: repo, Places: places[repo], Queue: []Waiting{}, Working: []Work{},
			Review: []Pull{}, Ready: []Pull{}, Landed: []Landed{}})
	}
	for i := range snap.Lanes {
		lanes[strings.ToLower(snap.Lanes[i].Repo)] = &snap.Lanes[i]
	}
	queue, err := d.Queue(ctx, tx)
	if err != nil {
		return err
	}
	for _, q := range queue {
		if l := lanes[strings.ToLower(q.Repo)]; l != nil {
			l.Queue = append(l.Queue, Waiting{Issue: q.Issue, Title: q.Title, Urgent: q.Urgent, Wait: string(q.Hold)})
		}
	}
	if err := readLaneClaims(ctx, tx, in, lanes); err != nil {
		return err
	}
	return readLanded(ctx, tx, lanes)
}

func readLaneClaims(ctx context.Context, tx pgx.Tx, in Inputs, lanes map[string]*Lane) error {
	rows, err := tx.Query(ctx, `
		select c.repo, c.issue, coalesce(i.title, ''), c.agent, s.model, c.opened_at, c.pull_number,
		       c.state = 'working' or c.fix_base_sha is not null, c.paused_at is not null,
		       coalesce(v.round, l.rounds, 0), coalesce(l.max_rounds, 3), v.reviewer_provider, v.model,
		       (select count(*) from review_findings f where f.repo = c.repo and f.pull = c.pull_number
		           and f.severity = 'blocking' and f.state in ('open', 'spec_unclear')),
		       c.conflict_at is not null, c.changes_requested,
		       case when c.gate_checked_at > now() - make_interval(secs => $1) then c.gate_checks end,
		       -- the head as the mirror has it, only while its pulls are polled
		       coalesce((select p.head_sha from pull_requests p join cursors k on k.repo = p.repo and k.stream = 'pulls'
		         where p.repo = c.repo and p.number = c.pull_number
		           and k.updated_at >= now() - make_interval(secs => $2)), '')
		  from claims c
		  left join issues i on i.repo = c.repo and i.number = c.issue
		  left join sessions s on s.id = c.session_id
		  left join review_loops l on l.repo = c.repo and l.pull = c.pull_number
		  left join lateral (select round, reviewer_provider, model from reviews r
		        where r.kind = 'review' and r.repo = c.repo and r.pull = c.pull_number and r.state <> 'superseded'
		        order by r.created_at desc limit 1) v on true
		 where c.closed_at is null order by c.opened_at`, gateStale.Seconds(), (2 * in.PollInterval).Seconds())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo, agent, head string
		var w Work
		var p Pull
		var working, requested bool
		var gate []reviews.Check
		if err := rows.Scan(&repo, &w.Issue, &w.Title, &agent, &w.Model, &w.OpenedAt, &w.Pull, &working, &w.Paused,
			&p.Round, &p.Rounds, &p.Reviewer, &p.Model, &p.Findings, &p.Conflict, &requested, &gate, &head); err != nil {
			return err
		}
		l := lanes[strings.ToLower(repo)]
		if l == nil {
			continue
		}
		if working {
			w.Agent = agent
			l.Working = append(l.Working, w)
			continue
		}
		p.Issue, p.Title, p.Pull = w.Issue, w.Title, w.Pull
		// A gate read on another head says nothing about this one.
		current := false
		for _, c := range gate {
			if c.Name == reviews.CheckGreen && head != "" && c.Head == head {
				p.Checks, current = c.Detail, true
			}
		}
		// What the store knows to be newer than the recorded gate keeps it in review.
		if current && reviews.Passed(gate) && !p.Conflict && !requested && p.Findings == 0 {
			l.Ready = append(l.Ready, p)
		} else {
			l.Review = append(l.Review, p)
		}
	}
	return rows.Err()
}

func readLanded(ctx context.Context, tx pgx.Tx, lanes map[string]*Lane) error {
	rows, err := tx.Query(ctx, `
		select p.repo, p.number, coalesce(i.title, ''), p.merged_at
		  from pull_requests p left join issues i on i.repo = p.repo and i.number = p.number
		 where p.merged_at >= date_trunc('day', now(), 'UTC') and `+store.WriteAllowedSQL("p.repo", "p.number")+`
		 order by p.merged_at desc`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo string
		var x Landed
		if err := rows.Scan(&repo, &x.Pull, &x.Title, &x.MergedAt); err != nil {
			return err
		}
		if l := lanes[strings.ToLower(repo)]; l != nil {
			l.Landed = append(l.Landed, x)
		}
	}
	return rows.Err()
}
