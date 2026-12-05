package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

func checkTask(ctx context.Context, tx pgx.Tx, task Task) ([]string, string, error) {
	var blockers []string
	if strings.TrimSpace(task.BlockedBy) != "none" {
		for _, value := range strings.Split(task.BlockedBy, ",") {
			value = strings.TrimSpace(value)
			if id, ok := strings.CutPrefix(value, "request:"); ok {
				blockers = append(blockers, "request:"+strings.ToLower(id))
			} else {
				info, reason, err := requiredIssue(ctx, tx, value, task.Repository)
				if err != nil || reason != "" {
					return nil, reason, err
				}
				blockers = append(blockers, info.Ref.String())
			}
		}
	}
	slices.Sort(blockers)
	blockers = slices.Compact(blockers)
	relations := slices.Clone(task.SubIssues)
	if task.Parent != "" {
		relations = append(relations, task.Parent)
	}
	for _, value := range relations {
		_, reason, err := requiredIssue(ctx, tx, value, task.Repository)
		if err != nil || reason != "" {
			return nil, reason, err
		}
	}
	graph, aliases, err := readGraph(ctx, tx)
	if err != nil {
		return nil, "", err
	}
	source := "request:" + task.RequestID
	for _, target := range blockers {
		if alias, ok := aliases[target]; ok {
			target = alias
		}
		graph[source] = append(graph[source], target)
	}
	if path := cycleFrom(graph, source); len(path) > 0 {
		// Ordinary references remain repository-qualified, so a cross-repository cycle is unambiguous.
		return nil, "dependency cycle: " + strings.Join(path, " → "), nil
	}
	return blockers, "", nil
}

// creationAliases yields one receipt alias per completed creation, without searching bodies.
const creationAliases = `select i.request_id::text,i.repo,coalesce((o.result->>'number')::int,m.number)
  from intake i join outbox o on o.idem_key=i.creation_key
  left join issues m on o.state<>'done' and m.repo=i.repo and not m.is_pr
   and position('<!-- coordinator:' || i.creation_key || ' -->' in m.body)>0
  where o.state='done' or m.number is not null`

// readGraph is called only under graph_lock. Creation receipts alias a request identity to the
// allocated issue identity, including the gap before follow-up processing or the next poll.
// After a lost creation reply the poller may know the issue first: its body marker also aliases
// the identity, so a caller referring to that number cannot bypass a reserved request edge.
func readGraph(ctx context.Context, tx pgx.Tx) (map[string][]string, map[string]string, error) {
	aliases := map[string]string{}
	rows, err := tx.Query(ctx, creationAliases)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id, repo string
		var n int
		if err = rows.Scan(&id, &repo, &n); err != nil {
			break
		}
		aliases["request:"+id] = issueRef{repo, n}.String()
	}
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if rows.Err() != nil {
		return nil, nil, rows.Err()
	}
	graph := map[string][]string{}
	rows, err = tx.Query(ctx, `select repo || '#' || issue,blocker_repo || '#' || blocker_issue from dependencies
 union all select 'request:' || request_id::text,blocker from intake_edges`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return nil, nil, err
		}
		if alias, ok := aliases[from]; ok {
			from = alias
		}
		if alias, ok := aliases[to]; ok {
			to = alias
		}
		graph[from] = append(graph[from], to)
	}
	return graph, aliases, rows.Err()
}

func cycleFrom(graph map[string][]string, source string) []string {
	visited := map[string]bool{}
	var visit func(string, []string) []string
	visit = func(node string, path []string) []string {
		if node == source && len(path) > 0 {
			return append(path, node)
		}
		if visited[node] {
			return nil
		}
		visited[node] = true
		for _, next := range graph[node] {
			if found := visit(next, append(slices.Clone(path), node)); found != nil {
				return found
			}
		}
		return nil
	}
	return visit(source, nil)
}

// A pending request is retryable until it has a terminal refusal or creation failure.
func resolveBlocker(ctx context.Context, tx pgx.Tx, ref string) (issueInfo, bool, string, error) {
	if id, ok := strings.CutPrefix(ref, "request:"); ok {
		var info issueInfo
		var state, reason string
		var receipt []byte
		err := tx.QueryRow(ctx, `select case when r.method<>'submit_task' then 'refused' else coalesce(o.state,r.result->>'status') end,
   case when r.method<>'submit_task' then 'request id belongs to another method' else coalesce(o.last_error,r.result->>'reason','') end,coalesce(i.repo,''),o.result
   from requests r left join intake i on i.request_id=r.request_id left join outbox o on o.idem_key=i.creation_key
   where r.request_id=$1`, id).Scan(&state, &reason, &info.Ref.Repo, &receipt)
		if err == pgx.ErrNoRows {
			return info, false, "", nil
		}
		if err != nil {
			return info, false, "", err
		}
		if state == "dead" || state == "refused" {
			return info, false, fmt.Sprintf("%s cannot be created: %s", ref, reason), nil
		}
		if state != "done" {
			return info, false, "", nil
		}
		var created struct {
			Number int
			ID     int64
			NodeID string `json:"node_id"`
		}
		if err := json.Unmarshal(receipt, &created); err != nil {
			return info, false, "", err
		}
		info.Ref.Number, info.ID, info.NodeID, info.State = created.Number, created.ID, created.NodeID, "open"
		err = tx.QueryRow(ctx, `select state from issues where repo=$1 and number=$2`, info.Ref.Repo, info.Ref.Number).Scan(&info.State)
		if err != nil && err != pgx.ErrNoRows {
			return info, false, "", err
		}
		return info, true, "", nil
	}
	parsed, err := parseIssue(ref, "")
	if err != nil {
		return issueInfo{}, false, "", err
	}
	info, err := resolveIssue(ctx, tx, parsed)
	if err == pgx.ErrNoRows {
		return info, false, fmt.Sprintf("referenced issue %s disappeared from the mirror", ref), nil
	}
	return info, err == nil, "", err
}
