// Package scope is the owner's view of the write scope (DESIGN §3, "Deployment and write scope"):
// what the coordinator would have written outside it (the held rows). It writes
// nothing. The scope itself comes from the repositories file.
package scope

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// Held is one held row: a write the coordinator decided on and did not send.
type Held struct {
	Repo    string
	Issue   int // 0: a new issue
	Kind    string
	What    string // the write, in words
	Created time.Time
}

// WouldWrite lists the store's deployment's held rows, of one repository or ("") all, in order.
func WouldWrite(ctx context.Context, s *store.Store, repo string) ([]Held, error) {
	var out []Held
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// A link names its other issue by GitHub's database id: the mirror says which issue that is.
		rows, err := tx.Query(ctx, `select o.payload->>'repo', coalesce((o.payload->>'issue')::int, 0), o.kind,
			coalesce(o.payload->'args', '{}'::jsonb)::text, o.created_at,
			coalesce((select oi.repo || '#' || oi.number from issues oi
			           where oi.database_id = coalesce((o.payload->'args'->>'blocker_id')::bigint, (o.payload->'args'->>'sub_id')::bigint)
			           limit 1), '')
			  from outbox o
			 where o.state = 'held' and o.deployment is not distinct from nullif(current_setting('coordinator.deployment', true), '')
			   and ($1 = '' or lower(o.payload->>'repo') = lower($1))
			 order by o.payload->>'repo', coalesce((o.payload->>'issue')::int, 0), o.id`, repo)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Held, error) {
			var h Held
			var args, other string
			if err := r.Scan(&h.Repo, &h.Issue, &h.Kind, &args, &h.Created, &other); err != nil {
				return h, err
			}
			h.What = describe(h.Kind, []byte(args))
			if other != "" {
				h.What += " (" + other + ")"
			}
			return h, nil
		})
		return err
	})
	return out, err
}

// describe says in words what a held write would have done.
func describe(kind string, args []byte) string {
	var a map[string]any
	dec := json.NewDecoder(strings.NewReader(string(args)))
	dec.UseNumber() // database ids stay integers, not 3.456789012e+09
	_ = dec.Decode(&a)
	str := func(k string) string { s, _ := a[k].(string); return s }
	switch kind {
	case outbox.KindLabel:
		if p, _ := a["present"].(bool); p {
			return "add label " + str("name")
		}
		return "remove label " + str("name")
	case outbox.KindLabelGroup:
		if str("value") == "" {
			return "remove every label " + str("prefix") + "…"
		}
		return "label " + str("value") + " (the only " + str("prefix") + "… label)"
	case outbox.KindBoardField:
		return fmt.Sprintf("board %s: %s", str("field_name"), str("option_name"))
	case outbox.KindComment:
		return "comment: " + firstLine(str("body"))
	case outbox.KindCreateIssue:
		return fmt.Sprintf("create issue %q", str("title"))
	case outbox.KindBlockedBy:
		return fmt.Sprintf("link: blocked by issue id %v", a["blocker_id"])
	case outbox.KindSubIssue:
		return fmt.Sprintf("link: sub-issue id %v", a["sub_id"])
	case outbox.KindBoardAdd:
		return "add to the board"
	case outbox.KindLand:
		return fmt.Sprintf("land %s into %s (%s)", str("head"), str("base"), str("method"))
	case outbox.KindLinkedBranch:
		return "create branch " + str("name")
	}
	return kind + " " + string(args)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}

// Print writes the report: per repository, per issue, one line per held write.
func Print(w io.Writer, held []Held) {
	if len(held) == 0 {
		fmt.Fprintln(w, "nothing held: the coordinator decided no write outside its write scope")
		return
	}
	repo, issue := "", -1
	for _, h := range held {
		if h.Repo != repo {
			repo, issue = h.Repo, -1
			fmt.Fprintf(w, "\n%s\n", repo)
		}
		if h.Issue != issue {
			issue = h.Issue
			if issue == 0 {
				fmt.Fprintln(w, "  new issues")
			} else {
				fmt.Fprintf(w, "  #%d\n", issue)
			}
		}
		fmt.Fprintf(w, "    %s  %s\n", h.Created.Local().Format("2006-01-02 15:04"), h.What)
	}
	fmt.Fprintf(w, "\n%d held writes\n", len(held))
}
