package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/white07S/coordinator-core/internal/claims"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/outbox"
)

// Run resumes unfinished intake after restart. Only the outbox worker writes to GitHub; this
// step can run on every MCP process because its row locks and completion bit make it once-only.
func (s *Service) Run(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.Advance(ctx); err != nil && ctx.Err() == nil {
			log.Error("intake: follow-ups failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Advance records follow-ups whose creation receipts are now available. Every task is handled
// in a short transaction, with no network access or wait for dependencies inside it.
func (s *Service) Advance(ctx context.Context) error {
	var ids []string
	err := s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select i.request_id::text from intake i join outbox o on o.idem_key=i.creation_key
   where i.repo=any($1) and o.state='done' and (not i.followups_enqueued or exists (select 1 from outbox link where link.state='dead' and link.kind in ('sub_issue','blocked_by') and starts_with(link.idem_key,'intake:' || i.request_id::text || ':'))) order by i.created_at`, s.Repositories)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := s.advanceOne(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	failures = append(failures, s.retireObservedEdges(ctx))
	return errors.Join(failures...)
}

func (s *Service) advanceOne(ctx context.Context, id string) error {
	if s.beforeAdvanceLock != nil {
		s.beforeAdvanceLock()
	}
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// Same order as Submit and the poller: graph first, then intake / issue state.
		if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
			return err
		}
		var data, receipt []byte
		var done, expired bool
		err := tx.QueryRow(ctx, `select i.task,i.followups_enqueued,o.result,i.created_at <= now() - make_interval(secs => $2) from intake i join outbox o on o.idem_key=i.creation_key
   where i.request_id=$1 and o.state='done' for update of i`, id, s.PendingBlockerTimeout.Seconds()).Scan(&data, &done, &receipt, &expired)
		if err != nil {
			return err
		}
		var task Task
		if err := json.Unmarshal(data, &task); err != nil {
			return err
		}
		var created struct {
			Number int    `json:"number"`
			ID     int64  `json:"id"`
			NodeID string `json:"node_id"`
		}
		if err := json.Unmarshal(receipt, &created); err != nil {
			return err
		}
		if created.Number <= 0 || created.ID <= 0 || created.NodeID == "" {
			return fmt.Errorf("intake %s: invalid creation receipt", id)
		}
		if err := abandonDeadLinks(ctx, tx, id, task.Repository, created.Number, s.isPublic(task.Repository)); err != nil {
			return err
		}
		if done {
			return nil
		}
		var boardQueued bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from outbox where idem_key=$1)`, "intake:"+id+":board").Scan(&boardQueued); err != nil {
			return err
		}
		var writes []outbox.Write
		add := func(suffix string, payload any) {
			writes = append(writes, outbox.Write{Repo: task.Repository, Issue: created.Number, Key: "intake:" + id + ":" + suffix, Payload: payload})
		}
		if !boardQueued {
			add("board", outbox.BoardAdd{Project: s.Board.ProjectID, ContentID: created.NodeID})
			status := task.Status
			if status == "" {
				status = "Backlog"
			}
			if task.Ready != nil { // the owner's approval: Todo, recorded, no grace
				status = "Todo" // the mark is recorded once the Status write is enqueued, below
				ready := fmt.Sprintf("Ready: approved for Todo by the owner, through the %s (%s).", task.Ready.Via, task.Ready.Ref)
				if s.isPublic(task.Repository) {
					ready = "Ready: approved for Todo by the owner." // where it was approved may be private
				}
				add("ready", outbox.Comment{Body: ready})
			}
			for _, field := range []struct {
				name, value string
				id          string
				options     map[string]string
			}{
				{"Project", s.Board.ProjectOf(task.Repository), s.Board.Project.ID, s.Board.Project.Options},
				{"Status", status, s.Board.Status.ID, s.Board.Status.Options},
				{"Size", task.Size, s.Board.Size.ID, s.Board.Size.Options},
			} {
				option, ok := field.options[field.value]
				if !ok {
					return fmt.Errorf("intake: board %s option %q is missing", field.name, field.value)
				}
				add("field:"+field.name, outbox.BoardField{Project: s.Board.ProjectID, ContentID: created.NodeID, FieldID: field.id, FieldName: field.name, OptionID: option, OptionName: field.value})
			}
			add("type", outbox.Label{Name: "type:" + task.Type, Present: true})
			if task.Who == "human only" {
				add("who", outbox.Label{Name: "who:human-only", Present: true})
			}
			// Accepted in the grey band of similarity: labelled, and the candidate named.
			var dupJSON []byte
			if err := tx.QueryRow(ctx, `select duplicate_of from intake where request_id=$1`, id).Scan(&dupJSON); err != nil {
				return err
			}
			if dupJSON != nil {
				var dup candidate
				if err := json.Unmarshal(dupJSON, &dup); err != nil {
					return err
				}
				if dup.Number == 0 && dup.Request != "" {
					// A task not created when this one was accepted: by now it may have its number.
					var n *int
					if err := tx.QueryRow(ctx, `select coalesce(n.issue_number, (o.result->>'number')::int) from intake n
						join outbox o on o.idem_key = n.creation_key where n.request_id = $1::uuid`, dup.Request).Scan(&n); err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
					if n != nil {
						dup.Number = *n
					}
				}
				add("possible-duplicate", outbox.Label{Name: "possible-duplicate", Present: true})
				add("possible-duplicate-comment", outbox.Comment{Body: fmt.Sprintf(
					"Possibly a duplicate of %s (%q, similarity %.2f). Comment `/dup-ok` to keep it, or `/dup-of #n` to close it as a duplicate.",
					dup.ref(), dup.Title, dup.Score)})
			}
		}
		// Links can wait for a creation independently of board fields and labels.
		rows, err := tx.Query(ctx, `select blocker from intake_edges where request_id=$1 order by blocker`, id)
		if err != nil {
			return err
		}
		refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		var closed bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from issues where repo=$1 and number=$2 and state='closed')`, task.Repository, created.Number).Scan(&closed); err != nil {
			return err
		}
		pending := false
		for _, ref := range refs {
			info, ready, reason, err := resolveBlocker(ctx, tx, ref)
			if err != nil {
				return err
			}
			if ready {
				recorded, err := linkRecorded(ctx, tx, id, "blocker:"+info.Ref.String())
				if err != nil {
					return err
				}
				if recorded {
					continue
				}
			}
			if closed {
				reason = "task closed before the blocker link could be added"
			} else if !ready && reason == "" && expired {
				reason = "deadline expired waiting for " + ref
			}
			if reason != "" {
				if err := abandonLink(ctx, tx, id, task.Repository, created.Number, "blocker:"+ref, reason, s.isPublic(task.Repository)); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `delete from intake_edges where request_id=$1 and blocker=$2`, id, ref); err != nil {
					return err
				}
				continue
			}
			if !ready {
				pending = true
				continue
			}
			add("blocker:"+info.Ref.String(), outbox.BlockedBy{BlockerID: info.ID})
		}
		// `blocked` is not intake's to write: reconcile adds it once the poller has seen a link
		// (DESIGN §1 review, a second writer removed in).
		for _, sub := range task.SubIssues {
			ref, err := parseIssue(sub, task.Repository)
			if err != nil {
				return err
			}
			recorded, err := linkRecorded(ctx, tx, id, "sub:"+ref.String())
			if err != nil {
				return err
			}
			if recorded {
				continue
			}
			info, reason, err := requiredIssue(ctx, tx, sub, task.Repository)
			if err != nil {
				return err
			}
			if reason != "" {
				if err := abandonLink(ctx, tx, id, task.Repository, created.Number, "sub:"+ref.String(), reason, s.isPublic(task.Repository)); err != nil {
					return err
				}
				continue
			}
			add("sub:"+info.Ref.String(), outbox.SubIssue{SubID: info.ID})
		}
		parentRecorded, err := linkRecorded(ctx, tx, id, "parent")
		if err != nil {
			return err
		}
		if task.Parent != "" && !parentRecorded {
			parent, reason, err := requiredIssue(ctx, tx, task.Parent, task.Repository)
			if err != nil {
				return err
			}
			if reason != "" {
				if err := abandonLink(ctx, tx, id, task.Repository, created.Number, "parent", reason, s.isPublic(task.Repository)); err != nil {
					return err
				}
			} else {
				writes = append(writes, outbox.Write{Repo: parent.Ref.Repo, Issue: parent.Ref.Number, Key: "intake:" + id + ":parent", Payload: outbox.SubIssue{SubID: created.ID}})
			}
		}
		if err := outbox.Enqueue(ctx, tx, writes...); err != nil {
			return err
		}
		if err := markIntakeReady(ctx, tx, task, created.Number, boardQueued); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update intake set issue_number=$2,issue_id=$3,node_id=$4,followups_enqueued=$5 where request_id=$1`, id, created.Number, created.ID, created.NodeID, !pending)
		return err
	})
}

// Retire dead creations, closed tasks and positively observed links after their write is done. Until
// then the reservation survives a poller's stale/absent adjacency list. Afterwards GitHub's
// mirror is authoritative, including a later owner removal of the link (DESIGN §1).
func (s *Service) retireObservedEdges(ctx context.Context) error {
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from intake_edges e using intake i, outbox c
   where e.request_id=i.request_id and i.repo=any($1) and c.idem_key=i.creation_key and c.state='dead'`, s.Repositories); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from intake_edges e using intake i, issues m, outbox c
   where e.request_id=i.request_id and i.repo=any($1) and c.idem_key=i.creation_key and c.state='done'
   and i.followups_enqueued
   and m.repo=i.repo and m.number=(c.result->>'number')::int and m.state='closed'`, s.Repositories); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `delete from intake_edges e using intake i, dependencies d,outbox o
   where e.request_id=i.request_id and i.repo=any($1) and i.followups_enqueued
   and d.repo=i.repo and d.issue=i.issue_number
   and (e.blocker=d.blocker_repo || '#' || d.blocker_issue or exists (
    select 1 from intake b join outbox c on c.idem_key=b.creation_key
     where e.blocker='request:' || b.request_id::text and b.repo=d.blocker_repo
     and c.state='done' and (c.result->>'number')::int=d.blocker_issue))
   and o.idem_key='intake:' || i.request_id::text || ':blocker:' || d.blocker_repo || '#' || d.blocker_issue
   and o.state='done'`, s.Repositories)
		return err
	})
}

// A missing link is terminal. The cause-keyed comment is also its durable once-only receipt.
func abandonLink(ctx context.Context, tx pgx.Tx, id, repo string, number int, link, reason string, public bool) error {
	key := "intake:" + id + ":" + link + ":abandoned"
	var exists bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from outbox where idem_key=$1)`, key).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	detail, err := json.Marshal(map[string]string{"request_id": id, "link": link, "reason": reason})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into audit_log(actor,action,repo,issue,detail) values('intake','intake.link_abandoned',$1,$2,$3)`, repo, number, string(detail)); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: number, Key: key, Payload: outbox.Comment{Body: givenUp(link, reason, public)}})
}

// The outbox already audited the refused delivery. Finish only intake's failed link rows,
// leaving other dead writes to their owner's recovery policy, and notify on the new issue.
func abandonDeadLinks(ctx context.Context, tx pgx.Tx, id, repo string, number int, public bool) error {
	rows, err := tx.Query(ctx, `select idem_key,last_error from outbox where state='dead'
 and kind in ('sub_issue','blocked_by') and starts_with(idem_key,$1) for update`, "intake:"+id+":")
	if err != nil {
		return err
	}
	type deadLink struct{ key, reason string }
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (deadLink, error) {
		var l deadLink
		err := row.Scan(&l.key, &l.reason)
		return l, err
	})
	if err != nil {
		return err
	}
	for _, link := range links {
		if _, err := tx.Exec(ctx, `update outbox set state='done',done_at=now(),result='{"abandoned":true}' where idem_key=$1`, link.key); err != nil {
			return err
		}
		name := strings.TrimPrefix(link.key, "intake:"+id+":")
		if name == "parent" { // Include the submitted parent reference in the notice.
			if err := tx.QueryRow(ctx, `select 'parent:' || (task->>'parent') from intake where request_id=$1`, id).Scan(&name); err != nil {
				return err
			}
		}
		if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: number, Key: link.key + ":abandoned", Payload: outbox.Comment{Body: givenUp(name, link.reason, public)}}); err != nil {
			return err
		}
		if ref, ok := strings.CutPrefix(name, "blocker:"); ok {
			if _, err := tx.Exec(ctx, `delete from intake_edges e where request_id=$1 and (blocker=$2 or exists(
    select 1 from intake b join outbox c on c.idem_key=b.creation_key where e.blocker='request:' || b.request_id::text
    and b.repo || '#' || (c.result->>'number')=$2))`, id, ref); err != nil {
				return err
			}
		}
	}
	return nil
}

func linkRecorded(ctx context.Context, tx pgx.Tx, id, link string) (bool, error) {
	key := "intake:" + id + ":" + link
	var recorded bool
	err := tx.QueryRow(ctx, `select exists(select 1 from outbox where idem_key=$1 or idem_key=$1 || ':abandoned')`, key).Scan(&recorded)
	return recorded, err
}

// markIntakeReady records submit_task's ready with the Status write the follow-ups just
// enqueued, once (the board writes are enqueued once).
func markIntakeReady(ctx context.Context, tx pgx.Tx, task Task, number int, boardQueued bool) error {
	if task.Ready == nil || boardQueued {
		return nil
	}
	return claims.MarkReady(ctx, tx, task.Repository, number, task.Ready.Via, task.Ready.Ref)
}

// givenUp says a link could not be added; with the reason outside a public repository (a refusal
// or an error may name an agent or the deployment).
func givenUp(link, reason string, public bool) string {
	if public {
		return fmt.Sprintf("Could not add %s. This link has been given up; please correct it on GitHub.", link)
	}
	return fmt.Sprintf("Could not add %s: %s. This link has been given up; please correct it on GitHub.", link, reason)
}

// isPublic says whether repo is public.
func (s *Service) isPublic(repo string) bool { return s.Public != nil && s.Public(repo) }
