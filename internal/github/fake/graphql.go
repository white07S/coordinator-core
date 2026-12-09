package fake

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type gqlRequest struct {
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables"`
	OperationName string         `json:"operationName"`
}

// LinkedBranchesPage is the fake's page size for linked branches (small, so paging is exercised).
var LinkedBranchesPage = 2

var gqlReads = map[string]bool{"OpenIssueDependencies": true, "PullReviews": true, "BoardItems": true, "LabelEvents": true, "StatusEvents": true, "RepoInfo": true, "LinkedBranches": true}

func isGraphQLRead(body []byte) bool {
	var req gqlRequest
	_ = json.Unmarshal(body, &req)
	return gqlReads[req.OperationName]
}

func gqlData(v any) (int, any) { return http.StatusOK, map[string]any{"data": v} }

// gqlError answers with an error of a type, as GitHub does ("NOT_FOUND", "UNPROCESSABLE" …).
func gqlError(typ, msg string) (int, any) {
	return http.StatusOK, map[string]any{"data": nil, "errors": []map[string]string{{"type": typ, "message": msg}}}
}

// graphql answers the operations package github sends, by operation name; g.mu is held.
func (g *GitHub) graphql(body []byte) (int, any) {
	var req gqlRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return http.StatusBadRequest, map[string]string{"message": "bad json"}
	}
	v := req.Variables
	str := func(k string) string { s, _ := v[k].(string); return s }
	num := func(k string) int { f, _ := v[k].(float64); return int(f) }
	now := time.Now()
	switch req.OperationName {
	case "FastForward":
		return g.updateRefs(v)
	case "OpenIssueDependencies", "PullReviews":
		st := g.view()
		repo := st.Repos[str("owner")+"/"+str("name")]
		if repo == nil {
			return gqlError("NOT_FOUND", "Could not resolve repository")
		}
		nodes := []map[string]any{}
		start := 0
		if a, ok := v["after"].(string); ok {
			start, _ = strconv.Atoi(a)
		}
		if req.OperationName == "OpenIssueDependencies" {
			for _, is := range sortedIssues(repo) {
				if is.IsPR || is.State != "open" {
					continue
				}
				refs := []map[string]any{}
				for _, id := range is.BlockedBy {
					for rn, rp := range st.Repos {
						for _, blocker := range rp.Issues {
							if blocker.ID == id {
								refs = append(refs, map[string]any{"number": blocker.Number, "state": strings.ToUpper(blocker.State), "updatedAt": blocker.UpdatedAt, "closedAt": blocker.ClosedAt, "repository": map[string]string{"nameWithOwner": rn}})
							}
						}
					}
				}
				nodes = append(nodes, map[string]any{"number": is.Number, "blockedBy": map[string]any{"nodes": refs[:min(100, len(refs))], "pageInfo": map[string]any{"hasNextPage": len(refs) > 100}}})
			}
			end := min(start+100, len(nodes))
			return gqlData(map[string]any{"repository": map[string]any{"issues": map[string]any{"nodes": nodes[start:end], "pageInfo": map[string]any{"hasNextPage": end < len(nodes), "endCursor": strconv.Itoa(end)}}}})
		}
		is := repo.Issues[num("number")]
		if is == nil {
			return gqlError("NOT_FOUND", "Could not resolve to a PullRequest")
		}
		for _, r := range is.Reviews {
			at := r.UpdatedAt
			if at.IsZero() {
				at = r.SubmittedAt
			}
			nodes = append(nodes, map[string]any{"fullDatabaseId": strconv.FormatInt(r.ID, 10), "state": r.State, "submittedAt": r.SubmittedAt, "updatedAt": at})
		}
		nodes = g.events(nodes)
		end := min(start+100, len(nodes))
		return gqlData(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviews": map[string]any{"nodes": nodes[start:end], "pageInfo": map[string]any{"hasNextPage": end < len(nodes), "endCursor": strconv.Itoa(end)}}}}})
	case "BoardItems":
		st := g.view()
		var p *Project
		for _, pr := range st.Projects {
			if pr.Login == str("login") && pr.Number == num("number") {
				p = pr
			}
		}
		if p == nil {
			return gqlError("NOT_FOUND", "Could not resolve to a ProjectV2")
		}
		nodes := []map[string]any{}
		for _, it := range p.Items {
			repo, is := findByNode(st, it.ContentID)
			if is == nil {
				continue
			}
			var values []map[string]any
			for fid, val := range it.Values {
				f := p.Fields[fid]
				values = append(values, map[string]any{"name": f.Options[val.OptionID], "updatedAt": val.UpdatedAt,
					"field": map[string]string{"name": f.Name}})
			}
			nodes = append(nodes, map[string]any{"id": it.ID, "updatedAt": it.UpdatedAt, "fieldValues": map[string]any{"nodes": values},
				"content": map[string]any{"number": is.Number, "repository": map[string]string{"nameWithOwner": repo}}})
		}
		start := 0
		if a, ok := v["after"].(string); ok {
			start, _ = strconv.Atoi(a)
		}
		end := min(start+100, len(nodes))
		return gqlData(map[string]any{"user": map[string]any{"projectV2": map[string]any{
			"updatedAt": p.UpdatedAt, "items": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": end < len(nodes), "endCursor": strconv.Itoa(end)}, "nodes": nodes[start:end]}}}})
	case "LabelEvents", "StatusEvents", "LinkedBranches", "RepoInfo":
		st := g.view()
		repo := st.Repos[str("owner")+"/"+str("name")]
		if repo == nil {
			return gqlError("NOT_FOUND", "Could not resolve to a Repository")
		}
		if req.OperationName == "RepoInfo" {
			return gqlData(map[string]any{"repository": map[string]any{"id": repo.NodeID,
				"defaultBranchRef": map[string]any{"target": map[string]string{"oid": repo.HeadOID}}}})
		}
		is := repo.Issues[num("number")]
		if is == nil {
			return gqlError("NOT_FOUND", "Could not resolve to an Issue")
		}
		if req.OperationName == "LinkedBranches" {
			// A connection of at most `LinkedBranchesPage` per page (GitHub's `first`), with a
			// cursor: a client that reads one page only misses the rest.
			start := 0
			if a, ok := v["after"].(string); ok && a != "" {
				start, _ = strconv.Atoi(a)
			}
			end := min(start+LinkedBranchesPage, len(is.LinkedBranches))
			var nodes []map[string]any
			for _, b := range is.LinkedBranches[start:end] {
				nodes = append(nodes, map[string]any{"ref": map[string]string{"name": b}})
			}
			return gqlData(map[string]any{"repository": map[string]any{"issue": map[string]any{
				"linkedBranches": map[string]any{"nodes": nodes,
					"pageInfo": map[string]any{"hasNextPage": end < len(is.LinkedBranches), "endCursor": strconv.Itoa(end)}}}}})
		}
		var nodes []map[string]any
		if req.OperationName == "StatusEvents" {
			for _, e := range is.StatusEvents {
				nodes = append(nodes, map[string]any{"createdAt": e.At, "status": e.Status, "wasAutomated": e.Automated,
					"actor": map[string]string{"__typename": e.Actor}, "project": map[string]string{"id": e.Project}})
			}
			return gqlData(map[string]any{"repository": map[string]any{"issue": map[string]any{
				"timelineItems": map[string]any{"nodes": nodes}}}})
		}
		for _, e := range is.LabelEvents {
			typ := "UnlabeledEvent"
			if e.Added {
				typ = "LabeledEvent"
			}
			nodes = append(nodes, map[string]any{"__typename": typ, "createdAt": e.At, "label": map[string]string{"name": e.Label},
				"actor": map[string]string{"__typename": cmp.Or(e.Actor, "User"), "login": e.Login}})
		}
		// The newest 100 events, or the 100 before the cursor (an index), as GitHub pages `last`.
		end := len(nodes)
		if b, ok := v["before"].(string); ok {
			end, _ = strconv.Atoi(b)
		}
		start := max(end-100, 0)
		return gqlData(map[string]any{"repository": map[string]any{"issue": map[string]any{
			"timelineItems": map[string]any{"nodes": nodes[start:end],
				"pageInfo": map[string]any{"hasPreviousPage": start > 0, "startCursor": strconv.Itoa(start)}}}}})
	case "AddToBoard":
		p := g.state.Projects[str("project")]
		repo, is := findByNode(g.state, str("content"))
		if p == nil || is == nil {
			return gqlError("NOT_FOUND", "Could not resolve to a node")
		}
		for _, it := range p.Items {
			if it.ContentID == is.NodeID {
				return gqlData(map[string]any{"addProjectV2ItemById": map[string]any{"item": map[string]string{"id": it.ID}}})
			}
		}
		it := &Item{ID: fmt.Sprintf("PVTI_%d", g.id()), ContentID: is.NodeID, UpdatedAt: now, Values: map[string]Value{}}
		p.Items = append(p.Items, it)
		p.UpdatedAt = now
		g.effect("board.add", repo, is.Number, it.ID)
		return gqlData(map[string]any{"addProjectV2ItemById": map[string]any{"item": map[string]string{"id": it.ID}}})
	case "SetField":
		p := g.state.Projects[str("project")]
		if p == nil {
			return gqlError("NOT_FOUND", "Could not resolve to a ProjectV2")
		}
		f, ok := p.Fields[str("field")]
		if _, optOK := f.Options[str("option")]; !ok || !optOK {
			return gqlError("NOT_FOUND", "Could not resolve field or option")
		}
		for _, it := range p.Items {
			if it.ID == str("item") {
				it.UpdatedAt, p.UpdatedAt = now, now
				it.Values[str("field")] = Value{OptionID: str("option"), UpdatedAt: githubTime(now)}
				repo, is := findByNode(g.state, it.ContentID)
				if f.Name == "Status" {
					is.StatusEvents = append(is.StatusEvents, StatusEvent{Project: p.NodeID, Status: f.Options[str("option")],
						Actor: "User", At: githubTime(now)})
				}
				g.effect("field", repo, is.Number, f.Name+"="+f.Options[str("option")])
				return gqlData(map[string]any{"updateProjectV2ItemFieldValue": map[string]any{
					"projectV2Item": map[string]string{"id": it.ID}}})
			}
		}
		return gqlError("NOT_FOUND", "Could not resolve to a ProjectV2Item")
	case "CreateLinkedBranch":
		repo, is := findByNode(g.state, str("issue"))
		if is == nil {
			return gqlError("NOT_FOUND", "Could not resolve to an Issue")
		}
		name := str("name")
		for _, rp := range g.state.Repos {
			for _, other := range rp.Issues {
				if slices.Contains(other.LinkedBranches, name) {
					return gqlError("UNPROCESSABLE", "Reference already exists")
				}
			}
		}
		is.LinkedBranches = append(is.LinkedBranches, name)
		g.effect("branch", repo, is.Number, name)
		return gqlData(map[string]any{"createLinkedBranch": map[string]any{"linkedBranch": map[string]string{"id": "LB_" + name}}})
	}
	return gqlError("BAD_REQUEST", "unknown operation "+strings.TrimSpace(req.OperationName))
}

func findByNode(st *state, nodeID string) (string, *Issue) {
	for rn, rp := range st.Repos {
		for _, is := range rp.Issues {
			if is.NodeID == nodeID {
				return rn, is
			}
		}
	}
	return "", nil
}
