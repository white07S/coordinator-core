package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
)

const repo = github.Repo("o/r")

func setup(t *testing.T, o github.Options) (*fake.GitHub, *github.Client) {
	t.Helper()
	f := fake.New()
	t.Cleanup(f.Close)
	f.AddRepo(string(repo))
	o.BaseURL = f.URL()
	if o.WriteSpacing == 0 {
		o.WriteSpacing = time.Millisecond
	}
	if o.MinPause == 0 {
		o.MinPause = 50 * time.Millisecond
	}
	return f, github.New("test-token", o)
}

func TestReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	f.AddProject("PVT_1", "owner", 7, map[string][]string{"Status": {"Todo", "In Progress"}})
	start := time.Now().Add(-time.Second)

	is, at, err := c.CreateIssue(ctx, repo, "first", "body", []string{"type:chore"})
	if err != nil || is.Number != 1 || at.IsZero() {
		t.Fatalf("create: %+v %v %v", is, at, err)
	}
	blocker, _, _ := c.CreateIssue(ctx, repo, "blocker", "", nil)
	labels, _, err := c.AddLabels(ctx, repo, 1, []string{"owner:claude"})
	if err != nil || !slices.Contains(labels, "owner:claude") || !slices.Contains(labels, "type:chore") {
		t.Fatalf("add labels: %v %v", labels, err)
	}
	if _, err := c.RemoveLabel(ctx, repo, 1, "type:chore"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RemoveLabel(ctx, repo, 1, "not-there"); err != nil {
		t.Fatalf("removing a missing label must succeed: %v", err)
	}
	if _, _, err := c.CreateComment(ctx, repo, 1, "hello"); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second add is "already exists": success
		if _, err := c.AddBlockedBy(ctx, repo, 1, blocker.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.AddSubIssue(ctx, repo, 2, is.ID); err != nil {
			t.Fatal(err)
		}
	}
	item, _, err := c.AddToBoard(ctx, "PVT_1", is.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if again, _, _ := c.AddToBoard(ctx, "PVT_1", is.NodeID); again != item {
		t.Fatalf("adding twice gave items %s and %s", item, again)
	}
	if _, err := c.SetSingleSelect(ctx, "PVT_1", item, fake.FieldID("Status"), fake.OptionID("Status", "In Progress")); err != nil {
		t.Fatal(err)
	}
	repoID, oid, err := c.RepoInfo(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second create finds the branch linked: success
		if _, err := c.CreateLinkedBranch(ctx, repo, 1, is.NodeID, repoID, oid, "1-first"); err != nil {
			t.Fatal(err)
		}
	}

	issues, err := c.ListIssuesSince(ctx, repo, start)
	if err != nil || len(issues) != 2 {
		t.Fatalf("list issues: %d %v", len(issues), err)
	}
	comments, err := c.ListCommentsSince(ctx, repo, start)
	if err != nil || len(comments) != 1 || comments[0].IssueNumber() != 1 {
		t.Fatalf("list comments: %+v %v", comments, err)
	}
	refs, err := c.BlockedBy(ctx, repo, 1)
	if err != nil || len(refs) != 1 || refs[0].Number != 2 || refs[0].Repo != repo {
		t.Fatalf("blocked by: %+v %v", refs, err)
	}
	if refs, _ := c.Blocking(ctx, repo, 2); len(refs) != 1 || refs[0].Number != 1 {
		t.Fatalf("blocking: %+v", refs)
	}
	if refs, _ := c.SubIssues(ctx, repo, 2); len(refs) != 1 || refs[0].Number != 1 {
		t.Fatalf("sub-issues: %+v", refs)
	}
	items, err := c.BoardItems(ctx, "owner", 7)
	if err != nil || len(items) != 1 || items[0].Fields["Status"].Name != "In Progress" || items[0].Number != 1 {
		t.Fatalf("board: %+v %v", items, err)
	}
	last, err := c.LastLabelChange(ctx, repo, 1, "owner:claude")
	if err != nil || last.IsZero() {
		t.Fatalf("last label change: %v %v", last, err)
	}
	if b, _ := c.LinkedBranches(ctx, repo, 1); !slices.Equal(b, []string{"1-first"}) {
		t.Fatalf("linked branches: %v", b)
	}
	// Each write applied exactly once, the repeats ("already exists") included:
	// issue×2, label add, label remove, comment, blocked_by, sub_issue, board.add, field, branch.
	if n := len(f.Effects()); n != 10 {
		t.Fatalf("%d effects, want 10: %+v", n, f.Effects())
	}
}

func TestPagesAndETags(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	for i := range 150 {
		f.AddIssue(string(repo), fmt.Sprintf("issue %d", i))
	}
	issues, err := c.ListIssuesSince(ctx, repo, time.Time{})
	if err != nil || len(issues) != 150 {
		t.Fatalf("got %d issues, %v", len(issues), err)
	}
	if _, err := c.ListIssuesSince(ctx, repo, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if f.NotModified() != 2 {
		t.Fatalf("%d reads answered 304, want 2 (both pages unchanged)", f.NotModified())
	}
}

func TestWriteOutcomes(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "x")

	f.DropNextReplies(1)
	_, _, err := c.CreateComment(ctx, repo, n, "dropped")
	if !github.IsOutcome(err, github.Unknown) {
		t.Fatalf("dropped reply: want unknown, got %v", err)
	}
	if got := len(f.Issue(string(repo), n).Comments); got != 1 {
		t.Fatalf("the dropped write was applied %d times, want 1", got)
	}

	f.FailNextWrites(1, 502)
	if _, _, err := c.AddLabels(ctx, repo, n, []string{"a"}); !github.IsOutcome(err, github.Unknown) {
		t.Fatalf("502: want unknown, got %v", err)
	}
	f.FailNextWrites(1, 422)
	if _, _, err := c.AddLabels(ctx, repo, n, []string{"a"}); !github.IsOutcome(err, github.Refused) {
		t.Fatalf("422: want refused, got %v", err)
	}
}

func TestSecondaryLimitPausesAllWrites(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{MinPause: 300 * time.Millisecond})
	n := f.AddIssue(string(repo), "x")
	f.SecondaryLimitNextWrites(1, 0)
	if _, _, err := c.CreateComment(ctx, repo, n, "a"); !github.IsOutcome(err, github.RateLimited) {
		t.Fatalf("want rate limited, got %v", err)
	}
	if !c.PausedUntil().After(time.Now()) {
		t.Fatal("no pause after a secondary limit")
	}
	start := time.Now()
	if _, _, err := c.AddLabels(ctx, repo, n, []string{"b"}); err != nil { // another kind of write
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("the next write went out after %s, during the pause", waited)
	}
	// Reads are not paused by a secondary limit on writes.
	f.SecondaryLimitNextWrites(1, 0)
	_, _, _ = c.CreateComment(ctx, repo, n, "c")
	start = time.Now()
	if _, _, err := c.GetIssue(ctx, repo, n); err != nil || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("read during a write pause: %v after %s", err, time.Since(start))
	}
}

func TestPrimaryLimitWaitsForReset(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "x")
	reset := time.Now().Add(2 * time.Second).Truncate(time.Second)
	f.SpendPrimaryLimit(reset)
	if _, _, err := c.GetIssue(ctx, repo, n); !github.IsOutcome(err, github.RateLimited) {
		t.Fatalf("want rate limited, got %v", err)
	}
	if _, _, err := c.GetIssue(ctx, repo, n); err != nil {
		t.Fatal(err)
	}
	if time.Now().Before(reset) {
		t.Fatal("the second call went out before the reset")
	}
}

func TestWritesAreSpaced(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{WriteSpacing: 150 * time.Millisecond})
	n := f.AddIssue(string(repo), "x")
	start := time.Now()
	for i := range 3 {
		if _, _, err := c.AddLabels(ctx, repo, n, []string{fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Fatalf("three writes in %s with 150 ms spacing", took)
	}
}

func TestReadsLagWrites(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "x")
	time.Sleep(20 * time.Millisecond)
	f.SetLag(200 * time.Millisecond)
	if _, _, err := c.AddLabels(ctx, repo, n, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	is, _, _ := c.GetIssue(ctx, repo, n)
	if slices.Contains(is.Labels, "new") {
		t.Fatal("a lagging read showed the write at once")
	}
	time.Sleep(250 * time.Millisecond)
	is, _, _ = c.GetIssue(ctx, repo, n)
	if !slices.Contains(is.Labels, "new") {
		t.Fatal("the write never became visible")
	}
}

// GraphQL reports errors with HTTP 200. Only errors GitHub types as refusals are definite; an
// untyped (internal) error may have applied a mutation: unknown.
func TestGraphQLErrorClasses(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	f.AddProject("PVT_1", "owner", 7, map[string][]string{"Status": {"Todo"}})
	n := f.AddIssue(string(repo), "x")
	is := f.Issue(string(repo), n)
	item, _, err := c.AddToBoard(ctx, "PVT_1", is.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	set := func() error {
		_, err := c.SetSingleSelect(ctx, "PVT_1", item, fake.FieldID("Status"), fake.OptionID("Status", "Todo"))
		return err
	}
	f.GraphQLErrorNextWrites(1, "")
	if err := set(); !github.IsOutcome(err, github.Unknown) {
		t.Fatalf("untyped GraphQL error: want unknown, got %v", err)
	}
	f.GraphQLErrorNextWrites(1, "NOT_FOUND")
	if err := set(); !github.IsOutcome(err, github.Refused) {
		t.Fatalf("NOT_FOUND: want refused, got %v", err)
	}
	f.GraphQLErrorNextWrites(1, "RATE_LIMITED")
	if err := set(); !github.IsOutcome(err, github.RateLimited) {
		t.Fatalf("RATE_LIMITED: want rate limited, got %v", err)
	}
}

// A write waiting for its slot when another call meets a secondary limit must not go out during
// the pause it did not see when it started waiting.
func TestWaitingWriteSeesANewPause(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{WriteSpacing: 100 * time.Millisecond, MinPause: time.Second})
	n := f.AddIssue(string(repo), "x")
	f.SecondaryLimitNextWrites(1, 0)
	start := time.Now()
	done := make(chan error, 2)
	go func() { _, _, err := c.CreateComment(ctx, repo, n, "a"); done <- err }() // meets the limit
	time.Sleep(20 * time.Millisecond)
	go func() { _, _, err := c.CreateComment(ctx, repo, n, "b"); done <- err }() // waits for its slot
	<-done
	<-done
	for _, e := range f.Effects() {
		if e.Kind == "comment" && e.At.Sub(start) < 900*time.Millisecond {
			t.Fatalf("a comment went out %s after the start, inside the 1 s pause", e.At.Sub(start))
		}
	}
}

// Linked branches come in pages; one past the first page is found.
func TestLinkedBranchFoundOnALaterPage(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "x")
	is := f.Issue(string(repo), n)
	repoID, oid, _ := c.RepoInfo(ctx, repo)
	for _, b := range []string{"b1", "b2", "b3"} { // the fake's page holds 2
		if _, err := c.CreateLinkedBranch(ctx, repo, n, is.NodeID, repoID, oid, b); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := c.LinkedBranches(ctx, repo, n); len(got) != 3 {
		t.Fatalf("linked branches %v", got)
	}
	if _, err := c.CreateLinkedBranch(ctx, repo, n, is.NodeID, repoID, oid, "b3"); err != nil {
		t.Fatalf("an existing branch on page 2 was not found: %v", err)
	}
}

func TestBoardPaginationAndRevisions(t *testing.T) {
	f, c := setup(t, github.Options{})
	f.AddProject("PVT_1", "owner", 7, map[string][]string{"Status": {"Todo"}})
	at := time.Now().UTC().Truncate(time.Second)
	n := f.AddIssue(string(repo), "issue")
	node := f.Issue(string(repo), n).NodeID
	f.EditProject("PVT_1", func(p *fake.Project) {
		p.UpdatedAt = at
		for i := range 105 {
			p.Items = append(p.Items, &fake.Item{ID: fmt.Sprintf("item-%d", i), ContentID: node, UpdatedAt: at,
				Values: map[string]fake.Value{fake.FieldID("Status"): {OptionID: fake.OptionID("Status", "Todo"), UpdatedAt: at}}})
		}
	})
	board, err := c.ReadBoard(context.Background(), "owner", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Items) != 105 || !board.UpdatedAt.Equal(at) {
		t.Fatalf("board: %+v", board)
	}
	for i, it := range board.Items {
		if it.Position != i || !it.UpdatedAt.Equal(at) || !it.Fields["Status"].UpdatedAt.Equal(at) {
			t.Fatalf("item %d: %+v", i, it)
		}
	}
}

func TestConditionalPagesKeepLink(t *testing.T) {
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "issue")
	at := time.Now()
	f.EditIssue(string(repo), n, func(is *fake.Issue) {
		for i := range 105 {
			is.Comments = append(is.Comments, fake.Comment{ID: int64(i + 10), Body: "comment", CreatedAt: at, UpdatedAt: at})
		}
	})
	f.OmitLinkOn304()
	for range 2 {
		comments, err := c.ListCommentsSince(context.Background(), repo, time.Time{})
		if err != nil || len(comments) != 105 {
			t.Fatalf("read %d comments: %v", len(comments), err)
		}
	}
	if f.NotModified() != 2 {
		t.Fatalf("304 pages=%d want 2", f.NotModified())
	}
}

func TestOpenDependenciesBulkPagesAndNestedOverflow(t *testing.T) {
	f, c := setup(t, github.Options{})
	target := f.AddIssue(string(repo), "target")
	ids := []int64{}
	for i := range 105 {
		n := f.AddIssue(string(repo), fmt.Sprintf("blocker %d", i))
		ids = append(ids, f.Issue(string(repo), n).ID)
	}
	closed := f.AddIssue(string(repo), "closed")
	f.EditIssue(string(repo), closed, func(is *fake.Issue) { is.State = "closed" })
	f.EditIssue(string(repo), target, func(is *fake.Issue) { is.BlockedBy = ids })
	lists, err := c.OpenIssueDependencies(context.Background(), repo)
	if err != nil || len(lists) != 106 || len(lists[target]) != 105 {
		t.Fatalf("lists=%d refs=%d err=%v", len(lists), len(lists[target]), err)
	}
	if _, ok := lists[closed]; ok {
		t.Fatal("closed issue included")
	}
	for _, ref := range lists[target] {
		if ref.Repo != repo {
			t.Fatalf("lost blocker repository: %+v", ref)
		}
	}
	// An overflow failure must not return a partially read graph.
	f.FailReadOnce(fmt.Sprintf("/repos/%s/issues/%d/dependencies/blocked_by?per_page=100", repo, target), 500)
	if lists, err := c.OpenIssueDependencies(context.Background(), repo); err == nil || lists != nil {
		t.Fatalf("partial graph %v %v", lists, err)
	}
}

func TestReviewPagesPreserveUpdateTime(t *testing.T) {
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "PR")
	at := time.Now().UTC().Truncate(time.Second)
	f.EditIssue(string(repo), n, func(is *fake.Issue) {
		is.IsPR = true
		for i := range 105 {
			is.Reviews = append(is.Reviews, fake.Review{ID: int64(i + 1000), State: "COMMENTED", SubmittedAt: at.Add(-time.Hour), UpdatedAt: at})
		}
	})
	reviews, err := c.ListReviews(context.Background(), repo, n)
	if err != nil || len(reviews) != 105 {
		t.Fatalf("reviews %d %v", len(reviews), err)
	}
	for i, r := range reviews {
		if r.ID != int64(i+1000) || !r.UpdatedAt.Equal(at) || !r.SubmittedAt.Equal(at.Add(-time.Hour)) {
			t.Fatalf("review %+v", r)
		}
	}
}

func TestFullPage304DiscoversNewNextPage(t *testing.T) {
	f, c := setup(t, github.Options{})
	n := f.AddIssue(string(repo), "issue")
	at := time.Now()
	f.OmitLinkOn304()
	add := func(first, last int) {
		f.EditIssue(string(repo), n, func(is *fake.Issue) {
			for i := first; i <= last; i++ {
				is.Comments = append(is.Comments, fake.Comment{ID: int64(i), Body: "fixture", CreatedAt: at, UpdatedAt: at})
			}
		})
	}
	add(1, 100)
	for _, count := range []int{100, 101, 200, 201} {
		switch count {
		case 101:
			add(101, 101)
		case 200:
			add(102, 200)
		case 201:
			add(201, 201)
		}
		comments, err := c.ListIssueComments(context.Background(), repo, n, time.Time{})
		if err != nil || len(comments) != count {
			t.Fatalf("comments=%d want %d: %v", len(comments), count, err)
		}
	}
	if f.NotModified() == 0 {
		t.Fatal("did not exercise 304")
	}
}

func TestDeletedReviewTargetIsGone(t *testing.T) {
	_, c := setup(t, github.Options{})
	_, err := c.ListReviews(context.Background(), repo, 999)
	if !github.IsGone(err) {
		t.Fatalf("deleted GraphQL target was not classified gone: %v", err)
	}
}

func TestDependencyClosureVersionsThroughBulkAndOverflow(t *testing.T) {
	for _, count := range []int{1, 101} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f, c := setup(t, github.Options{})
			at := time.Now().UTC().Truncate(time.Second)
			target := f.AddIssue(string(repo), "target")
			var ids []int64
			for range count {
				n := f.AddIssue(string(repo), "closed blocker")
				f.EditIssue(string(repo), n, func(is *fake.Issue) {
					is.State = "closed"
					is.UpdatedAt = at
					closed := at.Add(-time.Hour)
					is.ClosedAt = &closed
				})
				ids = append(ids, f.Issue(string(repo), n).ID)
			}
			f.EditIssue(string(repo), target, func(is *fake.Issue) { is.BlockedBy = ids })
			f.BeforeRead(func(r *http.Request) {
				if r.URL.Path != "/graphql" {
					return
				}
				var q struct{ Query string }
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
					return
				}
				if !strings.Contains(q.Query, "state updatedAt closedAt") {
					t.Error("query omitted blocker closure version")
				}
			})
			lists, err := c.OpenIssueDependencies(context.Background(), repo)
			if err != nil || len(lists[target]) != count {
				t.Fatalf("dependencies: %d, %v", len(lists[target]), err)
			}
			for _, ref := range lists[target] {
				if ref.State != "closed" || !ref.UpdatedAt.Equal(at) || ref.ClosedAt == nil || !ref.ClosedAt.Equal(at.Add(-time.Hour)) {
					t.Fatalf("lost closure version: %+v", ref)
				}
			}
		})
	}
}

// The workers' account is nobody's label edit, and a long history does not push an edit out of
// the window.
func TestLabelHistory(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{Worker: "Worker"})
	n := f.AddIssue(string(repo), "x")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := func(label string, added bool, min int, login string) fake.LabelEvent {
		return fake.LabelEvent{Label: label, Added: added, At: at.Add(time.Duration(min) * time.Minute), Login: login}
	}
	events := []fake.LabelEvent{ev("urgent", true, 0, "worker")}
	for i := 1; i <= 250; i++ {
		events = append(events, ev("noise", i%2 == 1, i, "owner"))
	}
	events = append(events, ev("changes-requested", true, 300, "owner"), ev("changes-requested", false, 301, "worker"))
	f.EditIssue(string(repo), n, func(is *fake.Issue) { is.LabelEvents = events })

	changes, err := c.LabelChanges(ctx, repo, n)
	if err != nil || len(changes) != 253 || changes[0].Label != "urgent" {
		t.Fatalf("%d changes, first %+v: %v", len(changes), changes[0], err)
	}
	if got := github.TrustedLabels([]string{"urgent"}, changes, "worker"); !slices.Equal(got, []string{"changes-requested"}) {
		t.Fatalf("trusted %v", got)
	}
	last, err := c.LastLabelChange(ctx, repo, n, "changes-requested")
	if err != nil || !last.Equal(at.Add(300*time.Minute)) {
		t.Fatalf("last change %v: %v", last, err)
	}
}
