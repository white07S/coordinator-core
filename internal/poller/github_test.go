//go:build github

package poller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
)

// TestGitHubMirror is deliberately opt-in: it writes only disposable issues in this repository.
// Run with the coordinator token in GH_TOKEN for this command only, via `just --command` so the
// storetest TEST_DATABASE_URL* settings come from the ignored .env. It never logs credentials.
func TestGitHubMirror(t *testing.T) {
	if os.Getenv("GH_TOKEN") == "" {
		t.Skip("GH_TOKEN is required for the tagged GitHub test")
	}
	// The live repository (owner/name, where disposable issues may be written) and board
	// (login/number) come from the environment: the deployment's own, never in core.
	realRepo, boardKey := os.Getenv("COORDINATOR_LIVE_REPO"), os.Getenv("COORDINATOR_LIVE_BOARD")
	boardLogin, boardNum, ok := strings.Cut(boardKey, "/")
	boardNumber, err := strconv.Atoi(boardNum)
	if realRepo == "" || !ok || err != nil {
		t.Fatal("COORDINATOR_LIVE_REPO (owner/name) and COORDINATOR_LIVE_BOARD (login/number) are required with GH_TOKEN")
	}
	e := newEnv(t)
	// Other tests use synthetic repository/board keys. Refuse to overwrite somebody else's
	// live-test mirror: this test's cleanup owns only keys that were empty at the start.
	e.count(0, `select count(*) from issues where repo=$1`, realRepo)
	e.count(0, `select count(*) from pull_requests where repo=$1`, realRepo)
	e.count(0, `select count(*) from cursors where repo=$1 or repo=$2`, realRepo, boardKey)
	e.count(0, `select count(*) from board_items where board=$1`, boardKey)
	e.repo = realRepo
	e.p.Config = Config{Repositories: []github.Repo{github.Repo(realRepo)}, BoardLogin: boardLogin, BoardNumber: boardNumber}
	e.p.GitHub = github.New(os.Getenv("GH_TOKEN"), github.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	api := liveAPI{token: os.Getenv("GH_TOKEN"), http: &http.Client{Timeout: 30 * time.Second}}
	repo := github.Repo(realRepo)
	// Discover the board and Status ids instead of copying production ids into the test.
	var boardInfo struct {
		Data struct {
			User struct {
				ProjectV2 struct {
					ID     string
					Fields struct {
						Nodes []struct {
							ID, Name string
							Options  []struct{ ID, Name string }
						}
					}
				}
			}
		}
	}
	api.must(t, ctx, "POST", "/graphql", map[string]any{"query": `query($login: String!, $number: Int!){user(login:$login){projectV2(number:$number){id fields(first:100){nodes{... on ProjectV2SingleSelectField{id name options{id name}}}}}}}`,
		"variables": map[string]any{"login": boardLogin, "number": boardNumber}}, &boardInfo)
	project := boardInfo.Data.User.ProjectV2
	if project.ID == "" {
		t.Fatal("board not returned")
	}
	var fieldID, optionID string
	for _, f := range project.Fields.Nodes {
		if f.Name == "Status" {
			fieldID = f.ID
			for _, o := range f.Options {
				if o.Name == "Todo" {
					optionID = o.ID
				}
			}
		}
	}
	if fieldID == "" || optionID == "" {
		t.Fatal("Status/Todo not returned")
	}

	var created []github.Issue
	var commentID int64
	var itemID string
	var linkAdded bool
	t.Cleanup(func() {
		// Cleanup gets its own context even when the test or a poll timed out.
		cleanCtx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		if linkAdded {
			api.cleanup(t, cleanCtx, "DELETE", fmt.Sprintf("/repos/%s/issues/%d/dependencies/blocked_by/%d", repo, created[0].Number, created[1].ID), nil)
		}
		if commentID != 0 {
			api.cleanup(t, cleanCtx, "DELETE", fmt.Sprintf("/repos/%s/issues/comments/%d", repo, commentID), nil)
		}
		if len(created) > 0 {
			api.cleanup(t, cleanCtx, "DELETE", fmt.Sprintf("/repos/%s/issues/%d/labels/type:chore", repo, created[0].Number), nil)
		}
		for _, is := range created {
			api.cleanup(t, cleanCtx, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", repo, is.Number), map[string]any{"state": "closed", "state_reason": "not_planned"})
			// Remove board items created by either this test or the board's auto-add workflow.
			var memberships struct {
				Data struct {
					Node struct {
						ProjectItems struct {
							Nodes []struct {
								ID      string
								Project struct{ ID string }
							}
						}
					}
				}
			}
			if err := api.call(cleanCtx, "POST", "/graphql", map[string]any{"query": `query($id:ID!){node(id:$id){... on Issue{projectItems(first:100){nodes{id project{id}}}}}}`, "variables": map[string]any{"id": is.NodeID}}, &memberships); err != nil {
				t.Errorf("cleanup memberships #%d: %v", is.Number, err)
			}
			for _, it := range memberships.Data.Node.ProjectItems.Nodes {
				api.cleanup(t, cleanCtx, "POST", "/graphql", map[string]any{"query": `mutation($project:ID!,$item:ID!){deleteProjectV2Item(input:{projectId:$project,itemId:$item}){deletedItemId}}`, "variables": map[string]any{"project": it.Project.ID, "item": it.ID}})
			}
			var closed struct {
				State  string
				Labels []struct{ Name string }
			}
			api.must(t, cleanCtx, "GET", fmt.Sprintf("/repos/%s/issues/%d", repo, is.Number), nil, &closed)
			if closed.State != "closed" || len(closed.Labels) != 0 {
				t.Errorf("cleanup verification failed for #%d", is.Number)
			}
			t.Logf("closed and cleaned fixture issue #%d (%s)", is.Number, is.NodeID)
		}
		if commentID != 0 {
			status, err := api.status(cleanCtx, "GET", fmt.Sprintf("/repos/%s/issues/comments/%d", repo, commentID), nil, nil)
			if err != nil || status != 404 {
				t.Errorf("deleted comment verification: status %d error %v", status, err)
			}
		}
		if len(created) > 0 {
			refs, err := e.p.GitHub.BlockedBy(cleanCtx, repo, created[0].Number)
			if err != nil || len(refs) != 0 {
				t.Errorf("dependency cleanup verification: %d links, %v", len(refs), err)
			}
		}
		t.Logf("cleanup complete: comment %d, dependency, label and board item %s removed; fixture issues retained closed", commentID, itemID)
	})
	for _, suffix := range []string{"mirror", "blocker"} {
		is, _, err := e.p.GitHub.CreateIssue(ctx, repo, "Disposable poller integration: "+suffix+" "+e.name,
			"Temporary fixture for the tagged GitHub test. It will be closed and its test changes removed.", []string{})
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, is)
		t.Logf("created fixture issue #%d (%s)", is.Number, is.NodeID)
	}
	target := created[0]
	beforeBoard, err := e.p.GitHub.ReadBoard(ctx, boardLogin, boardNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("board before add: %s", beforeBoard.UpdatedAt.Format(time.RFC3339))
	var addedBoard github.Board
	itemID, _, err = e.p.GitHub.AddToBoard(ctx, project.ID, target.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	addedBoard, err = e.p.GitHub.ReadBoard(ctx, boardLogin, boardNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("board after add: %s", addedBoard.UpdatedAt.Format(time.RFC3339))
	// A complete initial rebuild precedes the owner-like edits being timed.
	if err := e.p.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	var initial github.Issue
	initial, _, err = e.p.GitHub.GetIssue(ctx, repo, target.Number)
	if err != nil {
		t.Fatal(err)
	}
	// Separate the link from earlier changes by more than GitHub's timestamp resolution.
	time.Sleep(2 * time.Second)
	linkStart := time.Now()
	if _, err = e.p.GitHub.AddBlockedBy(ctx, repo, target.Number, created[1].ID); err != nil {
		t.Fatal(err)
	}
	linkAdded = true
	for {
		refs, readErr := e.p.GitHub.BlockedBy(ctx, repo, target.Number)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(refs) == 1 {
			break
		}
		if time.Since(linkStart) > 30*time.Second {
			t.Fatal("dependency not visible within 30 seconds")
		}
		time.Sleep(time.Second)
	}
	time.Sleep(2 * time.Second)
	after, _, err := e.p.GitHub.GetIssue(ctx, repo, target.Number)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Blocked by timestamp probe: before=%s after=%s changed=%v", initial.UpdatedAt.Format(time.RFC3339), after.UpdatedAt.Format(time.RFC3339), !after.UpdatedAt.Equal(initial.UpdatedAt))
	// Register a deliberately inert consumer: no real work commands are interpreted.
	e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { return nil })
	changeStart := time.Now()
	if _, _, err = e.p.GitHub.AddLabels(ctx, repo, target.Number, []string{"type:chore"}); err != nil {
		t.Fatal(err)
	}
	commentID, _, err = e.p.GitHub.CreateComment(ctx, repo, target.Number, "Disposable poller visibility probe (not a command).")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.p.GitHub.SetSingleSelect(ctx, project.ID, itemID, fieldID, optionID); err != nil {
		t.Fatal(err)
	}
	for {
		if err := e.p.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		var mirrored bool
		e.query(&mirrored, `select
            exists(select 1 from issues where repo=$1 and number=$2 and 'type:chore'=any(labels)) and
            exists(select 1 from dependencies where repo=$1 and issue=$2 and blocker_issue=$3) and
            exists(select 1 from inbox where source='issue_comment' and source_id=$4) and
            exists(select 1 from board_items where board=$5 and item_id=$6 and fields->'Status'->>'Name'='Todo')`,
			realRepo, target.Number, created[1].Number, fmt.Sprintf("%s:%d", repo, commentID), boardKey, itemID)
		if mirrored {
			if time.Since(changeStart) > time.Minute || time.Since(linkStart) > time.Minute {
				t.Fatal("mirrored changes took more than one minute")
			}
			t.Logf("label, comment %d, dependency and board item %s mirrored in %s (dependency %s)", commentID, itemID, time.Since(changeStart).Round(time.Millisecond), time.Since(linkStart).Round(time.Millisecond))
			break
		}
		if time.Since(changeStart) > time.Minute {
			t.Fatal("changes not mirrored within a minute")
		}
		time.Sleep(2 * time.Second)
	}
	fieldBoard, err := e.p.GitHub.ReadBoard(ctx, boardLogin, boardNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("board after Status edit: %s", fieldBoard.UpdatedAt.Format(time.RFC3339))
	api.must(t, ctx, "POST", "/graphql", map[string]any{"query": `mutation($project:ID!,$item:ID!){deleteProjectV2Item(input:{projectId:$project,itemId:$item}){deletedItemId}}`, "variables": map[string]any{"project": project.ID, "item": itemID}}, nil)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := e.p.pollBoard(ctx); err != nil {
			t.Fatal(err)
		}
		var count int
		e.query(&count, `select count(*) from board_items where board=$1 and item_id=$2`, boardKey, itemID)
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("removed board item remains mirrored")
		}
		time.Sleep(time.Second)
	}
	removedBoard, err := e.p.GitHub.ReadBoard(ctx, boardLogin, boardNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("board after removal: %s; item %s absent from mirror", removedBoard.UpdatedAt.Format(time.RFC3339), itemID)
}

// liveAPI is fixture setup/cleanup only. Its errors exclude request headers, credentials and
// response bodies. Production writes continue to use the outbox/client, never this helper.
type liveAPI struct {
	token string
	http  *http.Client
}

func (a *liveAPI) status(ctx context.Context, method, path string, payload, out any) (int, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, body)
	if err != nil {
		return 0, fmt.Errorf("construct fixture request")
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", github.APIVersion)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" {
		time.Sleep(time.Second)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fixture transport failed for %s %s", method, path)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read fixture reply failed")
	}
	if path == "/graphql" {
		var envelope struct{ Errors []json.RawMessage }
		if err := json.Unmarshal(data, &envelope); err != nil {
			return resp.StatusCode, fmt.Errorf("decode GraphQL fixture reply")
		}
		if len(envelope.Errors) > 0 {
			return resp.StatusCode, fmt.Errorf("GraphQL fixture request returned %d errors", len(envelope.Errors))
		}
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode fixture reply")
		}
	}
	return resp.StatusCode, nil
}
func (a *liveAPI) call(ctx context.Context, method, path string, payload, out any) error {
	status, err := a.status(ctx, method, path, payload, out)
	if err != nil {
		return err
	}
	if status >= 300 {
		return fmt.Errorf("fixture %s %s: HTTP %d", method, path, status)
	}
	return nil
}
func (a *liveAPI) must(t *testing.T, ctx context.Context, method, path string, payload, out any) {
	t.Helper()
	if err := a.call(ctx, method, path, payload, out); err != nil {
		t.Fatal(err)
	}
}
func (a *liveAPI) cleanup(t *testing.T, ctx context.Context, method, path string, payload any) {
	t.Helper()
	if err := a.call(ctx, method, path, payload, nil); err != nil {
		// Deleting something the test did not get as far as adding is already clean.
		if method == "DELETE" && strings.HasSuffix(err.Error(), "HTTP 404") {
			return
		}
		t.Errorf("cleanup: %v", err)
	}
}
