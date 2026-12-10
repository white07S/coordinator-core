package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Repo is "owner/name".
type Repo string

func (r Repo) path() string { return "/repos/" + string(r) }

// Issue is an issue or a pull request as the issues API lists it.
type Issue struct {
	ID        int64      `json:"id"`
	NodeID    string     `json:"node_id"`
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	State     string     `json:"state"` // open, closed
	Labels    []string   `json:"-"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	IsPR      bool       `json:"-"`
}

type rawIssue struct {
	Issue
	RepositoryURL string                  `json:"repository_url"`
	RawLabels     []struct{ Name string } `json:"labels"`
	PullRequest   *struct{}               `json:"pull_request"`
}

func (r rawIssue) issue() Issue {
	is := r.Issue
	for _, l := range r.RawLabels {
		is.Labels = append(is.Labels, l.Name)
	}
	is.IsPR = r.PullRequest != nil
	return is
}

// Comment is an issue (or pull request conversation) comment.
type Comment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"` // who wrote it (commands count only the owner's)
	Body      string    `json:"body"`
	IssueURL  string    `json:"issue_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// IssueNumber is the number of the issue or pull request the comment is on.
func (c Comment) IssueNumber() int {
	n, _ := strconv.Atoi(c.IssueURL[strings.LastIndex(c.IssueURL, "/")+1:])
	return n
}

// Pull is a pull request.
type Pull struct {
	Number    int        `json:"number"`
	State     string     `json:"state"`
	Body      string     `json:"body"`
	MergedAt  *time.Time `json:"merged_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	// MergeCommit is the commit a merged pull request landed as.
	MergeCommit string `json:"merge_commit_sha"`
	Head        struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
}

// Checks is the state of a commit's check runs: success when every run has completed without
// failing (success, neutral or skipped) and there is at least one; failure when any completed
// run failed; pending otherwise (none yet, or some still running).
type Checks string

const (
	ChecksSuccess Checks = "success"
	ChecksPending Checks = "pending"
	ChecksFailure Checks = "failure"
)

// CheckRun is one check run of a commit. Use Completed to tell whether it has finished.
type CheckRun struct {
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	CheckSuite  struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

// Completed says whether the run has finished: GitHub says so, or it has a conclusion and a
// completion time. GitHub can leave the status of a finished run at "in_progress".
func (r CheckRun) Completed() bool {
	return r.Status == "completed" || r.Conclusion != "" && r.CompletedAt != nil
}

// failed says whether a completed run counts against its commit.
func (r CheckRun) failed() bool {
	return r.Completed() && r.Conclusion != "success" && r.Conclusion != "neutral" && r.Conclusion != "skipped"
}

// CheckSuiteStatus reads the status of a check suite (queued, in_progress, completed, …).
func (c *Client) CheckSuiteStatus(ctx context.Context, repo Repo, id int64) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	_, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/check-suites/%d", repo.path(), id), nil, &out)
	return out.Status, err
}

// CheckRuns reads the check runs of a commit (every app's, every page).
func (c *Client) CheckRuns(ctx context.Context, repo Repo, sha string) ([]CheckRun, error) {
	var out []CheckRun
	err := c.pages(ctx, fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", repo.path(), sha), func(b []byte) (bool, error) {
		var page struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		out = append(out, page.CheckRuns...)
		return true, nil
	})
	return out, err
}

// StateOf is the state of a commit with these check runs.
func StateOf(runs []CheckRun) Checks {
	failed, running := 0, 0
	for _, r := range runs {
		switch {
		case !r.Completed():
			running++
		case r.failed():
			failed++
		}
	}
	switch {
	case failed > 0:
		return ChecksFailure
	case len(runs) == 0 || running > 0:
		return ChecksPending
	}
	return ChecksSuccess
}

// CheckState reads the state of a commit's check runs.
func (c *Client) CheckState(ctx context.Context, repo Repo, sha string) (Checks, error) {
	runs, err := c.CheckRuns(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	return StateOf(runs), nil
}

// CheckFailure is a completed check run that failed: its name, its output's title and summary
// (as the check wrote them, possibly empty), and where to read it.
type CheckFailure struct {
	Name, Title, Summary, URL string
}

// CheckFailures reads the failed check runs of a commit (every app's, every page): completed
// with a conclusion other than success, neutral or skipped, as CheckState counts them.
func (c *Client) CheckFailures(ctx context.Context, repo Repo, sha string) ([]CheckFailure, error) {
	var out []CheckFailure
	err := c.pages(ctx, fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", repo.path(), sha), func(b []byte) (bool, error) {
		var page struct {
			CheckRuns []struct {
				CheckRun
				HTMLURL string `json:"html_url"`
				Output  struct {
					Title   string `json:"title"`
					Summary string `json:"summary"`
				} `json:"output"`
			} `json:"check_runs"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page.CheckRuns {
			if r.failed() {
				out = append(out, CheckFailure{Name: r.Name, Title: r.Output.Title, Summary: r.Output.Summary, URL: r.HTMLURL})
			}
		}
		return true, nil
	})
	return out, err
}

// CompareFiles lists the paths changed between two commits (base...head).
func (c *Client) CompareFiles(ctx context.Context, repo Repo, base, head string) ([]string, error) {
	var out struct {
		Files []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		} `json:"files"`
	}
	if _, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/compare/%s...%s", repo.path(), base, head), nil, &out); err != nil {
		return nil, err
	}
	var files []string
	for _, f := range out.Files {
		files = append(files, f.Filename)
		if f.PreviousFilename != "" {
			files = append(files, f.PreviousFilename)
		}
	}
	return files, nil
}

// PullFiles lists the paths a pull request changes (and, for a rename, its old path too).
func (c *Client) PullFiles(ctx context.Context, repo Repo, pr int) ([]string, error) {
	var out []string
	err := c.pages(ctx, fmt.Sprintf("%s/pulls/%d/files?per_page=100", repo.path(), pr), func(b []byte) (bool, error) {
		var page []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, f := range page {
			out = append(out, f.Filename)
			if f.PreviousFilename != "" {
				out = append(out, f.PreviousFilename)
			}
		}
		return true, nil
	})
	return out, err
}

// Review is a pull request review.
type Review struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"` // APPROVED, CHANGES_REQUESTED, COMMENTED, …
	SubmittedAt time.Time `json:"submitted_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Feedback is one piece of a pull request's review: a review's summary, a comment on a line of
// the diff (Path, Line), or a comment in its conversation.
type Feedback struct {
	Author string
	State  string // a review's: CHANGES_REQUESTED, COMMENTED, APPROVED; empty for a comment
	Path   string
	Line   int
	Body   string
	At     time.Time
}

// PullFeedback reads a pull request's reviews with a summary, its comments on the diff, and the
// comments in its conversation, oldest first.
func (c *Client) PullFeedback(ctx context.Context, repo Repo, pr int) ([]Feedback, error) {
	type user struct {
		Login string `json:"login"`
	}
	var out []Feedback
	err := c.pages(ctx, fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", repo.path(), pr), func(b []byte) (bool, error) {
		var page []struct {
			User        user      `json:"user"`
			State       string    `json:"state"`
			Body        string    `json:"body"`
			SubmittedAt time.Time `json:"submitted_at"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page {
			if strings.TrimSpace(r.Body) != "" {
				out = append(out, Feedback{Author: r.User.Login, State: r.State, Body: r.Body, At: r.SubmittedAt})
			}
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	err = c.pages(ctx, fmt.Sprintf("%s/pulls/%d/comments?per_page=100", repo.path(), pr), func(b []byte) (bool, error) {
		var page []struct {
			User      user      `json:"user"`
			Path      string    `json:"path"`
			Line      int       `json:"line"`
			Original  int       `json:"original_line"` // the line of an outdated comment
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page {
			line := r.Line
			if line == 0 {
				line = r.Original
			}
			out = append(out, Feedback{Author: r.User.Login, Path: r.Path, Line: line, Body: r.Body, At: r.CreatedAt})
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	err = c.pages(ctx, fmt.Sprintf("%s/issues/%d/comments?per_page=100", repo.path(), pr), func(b []byte) (bool, error) {
		var page []struct {
			User      user      `json:"user"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page {
			out = append(out, Feedback{Author: r.User.Login, Body: r.Body, At: r.CreatedAt})
		}
		return true, nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, err
}

// IssueRef names an issue in a dependency or sub-issue list.
type IssueRef struct {
	ClosedAt  *time.Time `json:"closed_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ID        int64      `json:"id"`
	Number    int        `json:"number"`
	State     string     `json:"state"`
	Repo      Repo       `json:"-"`
	URL       string     `json:"html_url"`
}

var repoInURL = regexp.MustCompile(`github\.com/([^/]+/[^/]+)/(issues|pull)/`)

func (r *IssueRef) fill() {
	if m := repoInURL.FindStringSubmatch(r.URL); m != nil {
		r.Repo = Repo(m[1])
	}
}

// ListIssuesSince lists issues and pull requests updated at or after since, oldest update first.
// GitHub's `since` and ordering are not exact: the poller reads with an overlap (DESIGN §4).
func (c *Client) ListIssuesSince(ctx context.Context, repo Repo, since time.Time) ([]Issue, error) {
	q := url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	var out []Issue
	err := c.pages(ctx, repo.path()+"/issues?"+q.Encode(), func(b []byte) (bool, error) {
		var page []rawIssue
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page {
			out = append(out, r.issue())
		}
		return true, nil
	})
	return out, err
}

// ListIssuesCreatedSince lists issues created at or after since, newest first; intake uses it to
// find an issue it may have created before an unknown outcome (DESIGN §3).
func (c *Client) ListIssuesCreatedSince(ctx context.Context, repo Repo, since time.Time) ([]Issue, error) {
	q := url.Values{"state": {"all"}, "sort": {"created"}, "direction": {"desc"}, "per_page": {"100"}}
	var out []Issue
	err := c.pages(ctx, repo.path()+"/issues?"+q.Encode(), func(b []byte) (bool, error) {
		var page []rawIssue
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for _, r := range page {
			if r.CreatedAt.Before(since) {
				return false, nil
			}
			out = append(out, r.issue())
		}
		return true, nil
	})
	return out, err
}

var issueReadPath = regexp.MustCompile(`^/repos/[^/]+/[^/]+/issues/[0-9]+$`)

// GetIssue reads one issue, with GitHub's clock at the reply: what was read was true then (or
// earlier, since reads can lag).
func (c *Client) GetIssue(ctx context.Context, repo Repo, number int) (Issue, time.Time, error) {
	var r rawIssue
	resp, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", repo.path(), number), nil, &r)
	if err != nil {
		return Issue{}, time.Time{}, err
	}
	if r.Number != number || (r.RepositoryURL != "" && !strings.EqualFold(r.RepositoryURL, c.restURL+repo.path())) {
		return Issue{}, time.Time{}, &Error{Outcome: Refused, Status: http.StatusGone, Message: "issue identity changed"}
	}
	return r.issue(), resp.date, nil
}

// ListCommentsSince lists issue and pull-request conversation comments of a repository updated at
// or after since, oldest first.
func (c *Client) ListCommentsSince(ctx context.Context, repo Repo, since time.Time) ([]Comment, error) {
	q := url.Values{"sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	return c.comments(ctx, repo.path()+"/issues/comments?"+q.Encode())
}

// ListIssueComments lists one issue's comments updated at or after since (ascending by id).
func (c *Client) ListIssueComments(ctx context.Context, repo Repo, number int, since time.Time) ([]Comment, error) {
	q := url.Values{"per_page": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	return c.comments(ctx, fmt.Sprintf("%s/issues/%d/comments?%s", repo.path(), number, q.Encode()))
}

func (c *Client) comments(ctx context.Context, path string) ([]Comment, error) {
	var out []Comment
	err := c.pages(ctx, path, func(b []byte) (bool, error) {
		var page []Comment
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		out = append(out, page...)
		return true, nil
	})
	return out, err
}

// ListPullsUpdatedSince lists pull requests updated at or after since, newest update first. The
// pulls API has no `since`: it reads pages until the updates are older.
func (c *Client) ListPullsUpdatedSince(ctx context.Context, repo Repo, since time.Time) ([]Pull, error) {
	q := url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"100"}}
	var out []Pull
	err := c.pages(ctx, repo.path()+"/pulls?"+q.Encode(), func(b []byte) (bool, error) {
		var page []Pull
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		more := false
		for _, p := range page {
			if p.UpdatedAt.Before(since) {
				continue
			}
			more = true
			out = append(out, p)
		}
		// An older entry inside a page must not hide a later, in-window entry when GitHub's
		// ordering shifts. Stop only after a whole page is older than the overlap watermark.
		return more, nil
	})
	return out, err
}

// OpenPullsFromBranch lists the open pull requests whose head is branch in repo itself (not a
// fork): the per-session ceiling asks before it stops a claim whose PR the mirror may not show
// yet.
func (c *Client) OpenPullsFromBranch(ctx context.Context, repo Repo, branch string) ([]Pull, error) {
	owner, _, _ := strings.Cut(string(repo), "/")
	q := url.Values{"state": {"open"}, "head": {owner + ":" + branch}, "per_page": {"100"}}
	var out []Pull
	_, err := c.rest(ctx, http.MethodGet, repo.path()+"/pulls?"+q.Encode(), nil, &out)
	return out, err
}

// GetPull reads authoritative merge state; list responses alone are not the merge verdict.
func (c *Client) GetPull(ctx context.Context, repo Repo, number int) (Pull, error) {
	var p Pull
	_, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repo.path(), number), nil, &p)
	return p, err
}

// ListReviews uses GraphQL because REST omits updated_at. Submission time cannot safely
// enforce the dispatch watermark for a review edited or dismissed after submission.
func (c *Client) ListReviews(ctx context.Context, repo Repo, pr int) ([]Review, error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	var out []Review
	var after any
	for {
		var data struct {
			Repository struct {
				PullRequest *struct {
					Reviews struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							FullDatabaseID         string
							State                  string
							SubmittedAt, UpdatedAt time.Time
						}
					}
				}
			}
		}
		_, err := c.graphql(ctx, "PullReviews", `query PullReviews($owner:String!,$name:String!,$number:Int!,$after:String){
   repository(owner:$owner,name:$name){pullRequest(number:$number){reviews(first:100,after:$after){
    nodes{fullDatabaseId state submittedAt updatedAt} pageInfo{hasNextPage endCursor}
   }}}}`, map[string]any{"owner": owner, "name": name, "number": pr, "after": after}, false, &data)
		if err != nil {
			return nil, err
		}
		if data.Repository.PullRequest == nil {
			return nil, &Error{Outcome: Refused, Status: 404, Message: "pull request not returned"}
		}
		page := data.Repository.PullRequest.Reviews
		for _, r := range page.Nodes {
			id, err := strconv.ParseInt(r.FullDatabaseID, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("github: review ID: %w", err)
			}
			out = append(out, Review{ID: id, State: r.State, SubmittedAt: r.SubmittedAt, UpdatedAt: r.UpdatedAt})
		}
		if !page.PageInfo.HasNextPage {
			return out, nil
		}
		after = page.PageInfo.EndCursor
	}
}

// OpenIssueDependencies reads open issues in bulk, including empty adjacency lists. Nested
// overflow uses the paginated REST reader; no partial snapshot is returned on failure.
func (c *Client) OpenIssueDependencies(ctx context.Context, repo Repo) (map[int][]IssueRef, error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	out := map[int][]IssueRef{}
	var after any
	for {
		var data struct {
			Repository *struct {
				Issues struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []struct {
						Number    int
						BlockedBy struct {
							PageInfo struct{ HasNextPage bool }
							Nodes    []struct {
								Number     int
								State      string
								UpdatedAt  time.Time
								ClosedAt   *time.Time
								Repository struct{ NameWithOwner string }
							}
						}
					}
				}
			}
		}
		_, err := c.graphql(ctx, "OpenIssueDependencies", `query OpenIssueDependencies($owner:String!,$name:String!,$after:String){
   repository(owner:$owner,name:$name){issues(first:100,after:$after,states:OPEN){
    nodes{number blockedBy(first:100){nodes{number state updatedAt closedAt repository{nameWithOwner}} pageInfo{hasNextPage}}}
    pageInfo{hasNextPage endCursor}
   }}}`, map[string]any{"owner": owner, "name": name, "after": after}, false, &data)
		if err != nil {
			return nil, err
		}
		if data.Repository == nil {
			return nil, fmt.Errorf("github: dependency repository not returned")
		}
		page := data.Repository.Issues
		for _, is := range page.Nodes {
			refs := []IssueRef{}
			for _, r := range is.BlockedBy.Nodes {
				refs = append(refs, IssueRef{Number: r.Number, UpdatedAt: r.UpdatedAt, ClosedAt: r.ClosedAt, State: strings.ToLower(r.State), Repo: Repo(r.Repository.NameWithOwner)})
			}
			if is.BlockedBy.PageInfo.HasNextPage {
				refs, err = c.BlockedBy(ctx, repo, is.Number)
				if IsGone(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
			}
			out[is.Number] = refs
		}
		if !page.PageInfo.HasNextPage {
			return out, nil
		}
		after = page.PageInfo.EndCursor
	}
}

// BlockedBy lists the issues that block an issue ("Blocked by" links).
func (c *Client) BlockedBy(ctx context.Context, repo Repo, number int) ([]IssueRef, error) {
	return c.refs(ctx, fmt.Sprintf("%s/issues/%d/dependencies/blocked_by?per_page=100", repo.path(), number))
}

// Blocking lists the issues an issue blocks.
func (c *Client) Blocking(ctx context.Context, repo Repo, number int) ([]IssueRef, error) {
	return c.refs(ctx, fmt.Sprintf("%s/issues/%d/dependencies/blocking?per_page=100", repo.path(), number))
}

// Parent reads the child's current parent; 404 means there is no visible parent.
func (c *Client) Parent(ctx context.Context, repo Repo, number int) (*IssueRef, error) {
	var parent IssueRef
	_, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d/parent", repo.path(), number), nil, &parent)
	var apiErr *Error
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parent.fill()
	return &parent, nil
}

// SubIssues lists an issue's sub-issues.
func (c *Client) SubIssues(ctx context.Context, repo Repo, number int) ([]IssueRef, error) {
	return c.refs(ctx, fmt.Sprintf("%s/issues/%d/sub_issues?per_page=100", repo.path(), number))
}

func (c *Client) refs(ctx context.Context, path string) ([]IssueRef, error) {
	var out []IssueRef
	err := c.pages(ctx, path, func(b []byte) (bool, error) {
		var page []IssueRef
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		for i := range page {
			page[i].fill()
		}
		out = append(out, page...)
		return true, nil
	})
	return out, err
}

// pages follows the Link header from path, handing each page's body to each, until each says
// stop or there is no next page.
func (c *Client) pages(ctx context.Context, path string, each func([]byte) (bool, error)) error {
	next := c.restURL + path
	probes := 0
	for next != "" {
		current := next
		r, err := c.do(ctx, http.MethodGet, current, nil, false)
		if err != nil {
			return err
		}
		more, err := each(r.body)
		if err != nil {
			return fmt.Errorf("github: decode %s: %w", next, err)
		}
		if !more {
			return nil
		}
		next = nextLink(r.header.Get("Link"))
		// GitHub can return 304 without Link when an unchanged full page gained a
		// successor (verified live). A cached absence of next is not authoritative.
		if next == "" {
			var entries []json.RawMessage
			if json.Unmarshal(r.body, &entries) == nil && len(entries) == 100 {
				u, err := url.Parse(current)
				if err != nil {
					return err
				}
				q := u.Query()
				if !numberedListPath.MatchString(u.Path) || q.Get("per_page") != "100" || q.Has("after") || q.Has("before") {
					return nil
				}
				page := 1
				if q.Has("page") {
					page, err = strconv.Atoi(q.Get("page"))
					if err != nil || page < 1 {
						return fmt.Errorf("github: invalid numbered page")
					}
				}
				if probes >= maxPageProbes || page == int(^uint(0)>>1) {
					return fmt.Errorf("github: numbered page probe limit exceeded")
				}
				probes++
				q.Set("page", strconv.Itoa(page+1))
				u.RawQuery = q.Encode()
				next = u.String()
			}
		}
	}
	return nil
}

// Only these REST lists have a verified numbered-page contract. Dependency/sub-issue
// and future cursor-based endpoints must follow their server-supplied links exclusively.
var numberedListPath = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues|pulls|issues/comments|pulls/comments|issues/[0-9]+/comments|pulls/[0-9]+/(comments|reviews))$`)

// Bound speculative requests without silently accepting a potentially incomplete stream.
const maxPageProbes = 10

var linkNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextLink(h string) string {
	if m := linkNext.FindStringSubmatch(h); m != nil {
		return m[1]
	}
	return ""
}

// BoardItem is an issue on a Projects (v2) board, with its single-select fields.
type BoardItem struct {
	ItemID    string
	UpdatedAt time.Time
	Repo      Repo
	Number    int
	// Fields by name (Status, Project, Size …): the option's name and when it was last set.
	Fields map[string]FieldValue
	// Position is the item's place in the board's manual order, from 0.
	Position int
}

// FieldValue is a single-select value.
type FieldValue struct {
	Name      string
	UpdatedAt time.Time
}

const boardItemsQuery = `query BoardItems($login: String!, $number: Int!, $after: String) {
  user(login: $login) {
    projectV2(number: $number) {
      updatedAt
      items(first: 100, after: $after, orderBy: {field: POSITION, direction: ASC}) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id updatedAt
          fieldValues(first: 100) {
            pageInfo { hasNextPage }
            nodes {
              ... on ProjectV2ItemFieldSingleSelectValue {
                name updatedAt
                field { ... on ProjectV2SingleSelectField { name } }
              }
            }
          }
          content { ... on Issue { number repository { nameWithOwner } } }
        }
      }
    }
  }
}`

// BoardItems reads every issue on a user's board, in the board's manual order (readable
// through orderBy POSITION; a just-moved item can take a moment to show its new place).
func (c *Client) BoardItems(ctx context.Context, login string, number int) ([]BoardItem, error) {
	board, err := c.ReadBoard(ctx, login, number)
	return board.Items, err
}

// Board is a complete project reading, with its GitHub revision for snapshot deletion/order.
type Board struct {
	Items     []BoardItem
	UpdatedAt time.Time
}

// ReadBoard follows every item page. If the board changes during pagination, retry next poll
// rather than applying a mixed snapshot (especially important for deletions and positions).
func (c *Client) ReadBoard(ctx context.Context, login string, number int) (Board, error) {
	var board Board
	var out []BoardItem
	position := 0
	var after any
	for {
		var data struct {
			User struct {
				ProjectV2 *struct {
					UpdatedAt time.Time
					Items     struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							ID          string
							UpdatedAt   time.Time
							FieldValues struct {
								PageInfo struct{ HasNextPage bool }
								Nodes    []struct {
									Name      string
									UpdatedAt time.Time
									Field     struct{ Name string }
								}
							}
							Content struct {
								Number     int
								Repository struct{ NameWithOwner string }
							}
						}
					}
				}
			}
		}
		vars := map[string]any{"login": login, "number": number, "after": after}
		if _, err := c.graphql(ctx, "BoardItems", boardItemsQuery, vars, false, &data); err != nil {
			return Board{}, err
		}
		if data.User.ProjectV2 == nil {
			return Board{}, fmt.Errorf("github: board was not returned")
		}
		if after != nil && !board.UpdatedAt.Equal(data.User.ProjectV2.UpdatedAt) {
			return Board{}, fmt.Errorf("github: board changed during pagination")
		}
		board.UpdatedAt = data.User.ProjectV2.UpdatedAt
		items := data.User.ProjectV2.Items
		for _, n := range items.Nodes {
			position++
			// Refuse truncation rather than interpreting an incomplete field list as removals.
			if n.FieldValues.PageInfo.HasNextPage {
				return Board{}, fmt.Errorf("github: board item field list exceeds 100 values")
			}
			if n.Content.Number == 0 {
				continue // a draft or a pull request: not an issue
			}
			bi := BoardItem{ItemID: n.ID, UpdatedAt: n.UpdatedAt, Repo: Repo(n.Content.Repository.NameWithOwner), Number: n.Content.Number,
				Fields: map[string]FieldValue{}, Position: position - 1}
			for _, f := range n.FieldValues.Nodes {
				if f.Field.Name != "" {
					bi.Fields[f.Field.Name] = FieldValue{Name: f.Name, UpdatedAt: f.UpdatedAt}
				}
			}
			out = append(out, bi)
		}
		if !items.PageInfo.HasNextPage {
			board.Items = out
			return board, nil
		}
		after = items.PageInfo.EndCursor
	}
}

const labelEventsQuery = `query LabelEvents($owner: String!, $name: String!, $number: Int!, $before: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      timelineItems(last: 100, before: $before, itemTypes: [LABELED_EVENT, UNLABELED_EVENT]) {
        pageInfo { hasPreviousPage startCursor }
        nodes {
          __typename
          ... on LabeledEvent { createdAt actor { __typename login } label { name } }
          ... on UnlabeledEvent { createdAt actor { __typename login } label { name } }
        }
      }
    }
  }
}`

// Change is one change of a label or of the board Status, as the issue's timeline records it.
// The zero value is "no record".
type Change struct {
	At time.Time // GitHub's clock
	// Status is the value a Status change set; "" for a label.
	Status string
	// Actor is the kind of account that made it ("User", "Bot", ...), or "" when not told.
	Actor string
	// Automated says a board workflow made it.
	Automated bool
}

// ByPerson says the record shows a person made the change.
func (c Change) ByPerson() bool { return c.Actor == "User" && !c.Automated }

// ByMachine says the record shows a bot, an app or a board workflow made the change.
func (c Change) ByMachine() bool { return c.Automated || (c.Actor != "" && c.Actor != "User") }

type timelineNode struct {
	CreatedAt time.Time
	Actor     struct {
		Typename string `json:"__typename"`
		Login    string
	}
	Label        struct{ Name string }
	Typename     string `json:"__typename"`
	Status       string
	WasAutomated bool
	Project      struct{ ID string }
}

func (c *Client) timeline(ctx context.Context, op, query string, repo Repo, number int) ([]timelineNode, error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	var data struct {
		Repository struct {
			Issue struct {
				TimelineItems struct{ Nodes []timelineNode }
			}
		}
	}
	vars := map[string]any{"owner": owner, "name": name, "number": number}
	if _, err := c.graphql(ctx, op, query, vars, false, &data); err != nil {
		return nil, err
	}
	return data.Repository.Issue.TimelineItems.Nodes, nil
}

// maxLabelPages bounds the read of one issue's label history (100 events a page).
const maxLabelPages = 50

// labelEvents are all the label events of the issue, newest page first, so that a long history
// cannot push an edit out of sight. A history beyond maxLabelPages is an error, not a guess.
func (c *Client) labelEvents(ctx context.Context, repo Repo, number int) ([]timelineNode, error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	var all []timelineNode
	before := ""
	for range maxLabelPages {
		var data struct {
			Repository struct {
				Issue struct {
					TimelineItems struct {
						PageInfo struct {
							HasPreviousPage bool
							StartCursor     string
						}
						Nodes []timelineNode
					}
				}
			}
		}
		vars := map[string]any{"owner": owner, "name": name, "number": number}
		if before != "" {
			vars["before"] = before
		}
		if _, err := c.graphql(ctx, "LabelEvents", labelEventsQuery, vars, false, &data); err != nil {
			return nil, err
		}
		t := data.Repository.Issue.TimelineItems
		all = append(all, t.Nodes...)
		if !t.PageInfo.HasPreviousPage {
			return all, nil
		}
		before = t.PageInfo.StartCursor
	}
	return nil, fmt.Errorf("github: %s#%d has more than %d label events", repo, number, maxLabelPages*100)
}

// LastLabelChange is when label was last added to or removed from an issue by anyone but the
// workers' account (GitHub's clock), or the zero time.
func (c *Client) LastLabelChange(ctx context.Context, repo Repo, number int, label string) (time.Time, error) {
	last, err := c.LastLabelEdit(ctx, repo, number, label)
	return last.At, err
}

// LastLabelEdit is that change with who made it, or the zero Change. Reconcile tells lag from
// someone else's edit with it (DESIGN §1).
func (c *Client) LastLabelEdit(ctx context.Context, repo Repo, number int, label string) (Change, error) {
	nodes, err := c.labelEvents(ctx, repo, number)
	var last Change
	for _, n := range nodes {
		if c.worker != "" && strings.EqualFold(n.Actor.Login, c.worker) {
			continue // the workers' account is nobody's edit: what it did is not acted on
		}
		if n.Label.Name == label && n.CreatedAt.After(last.At) {
			last = Change{At: n.CreatedAt, Actor: n.Actor.Typename}
		}
	}
	return last, err
}

const statusEventsQuery = `query StatusEvents($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      timelineItems(last: 100, itemTypes: [PROJECT_V2_ITEM_STATUS_CHANGED_EVENT]) {
        nodes {
          ... on ProjectV2ItemStatusChangedEvent {
            createdAt status wasAutomated actor { __typename } project { id }
          }
        }
      }
    }
  }
}`

// StatusChanges are the changes of the issue's Status on the board project, in timeline order
// (the newest 100 of the issue).
func (c *Client) StatusChanges(ctx context.Context, repo Repo, number int, project string) ([]Change, error) {
	nodes, err := c.timeline(ctx, "StatusEvents", statusEventsQuery, repo, number)
	var changes []Change
	for _, n := range nodes {
		if n.Project.ID == project {
			changes = append(changes, Change{At: n.CreatedAt, Status: n.Status, Actor: n.Actor.Typename, Automated: n.WasAutomated})
		}
	}
	return changes, err
}

// LabelChange is one label added to or removed from an issue, and by whom.
type LabelChange struct {
	Label string
	Added bool
	At    time.Time
	Login string // the account that made it
}

// LabelChanges are all the label changes on the issue's timeline, oldest first.
func (c *Client) LabelChanges(ctx context.Context, repo Repo, number int) ([]LabelChange, error) {
	nodes, err := c.labelEvents(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	var out []LabelChange
	for _, n := range nodes {
		out = append(out, LabelChange{Label: n.Label.Name, Added: n.Typename == "LabeledEvent", At: n.CreatedAt, Login: n.Actor.Login})
	}
	slices.SortStableFunc(out, func(a, b LabelChange) int { return a.At.Compare(b.At) })
	return out, nil
}

// TrustedLabels is raw, the issue's labels on GitHub, as if the account untrusted had never
// changed any label: every label that account touched has the state the other accounts' last
// change left it in, or, when no other account touched it, the state it had before the first
// change of that account. This is the one rule by which the coordinator discounts a label edit
// by the workers' account (their token can label issues, and must not steer the board). With no
// untrusted account, raw is returned as it is.
func TrustedLabels(raw []string, changes []LabelChange, untrusted string) []string {
	if untrusted == "" {
		return raw
	}
	touched := map[string]bool{}
	for _, c := range changes {
		if strings.EqualFold(c.Login, untrusted) {
			touched[c.Label] = true
		}
	}
	if len(touched) == 0 {
		return raw
	}
	out := slices.DeleteFunc(slices.Clone(raw), func(l string) bool { return touched[l] })
	for l := range touched {
		var present, decided bool
		for _, c := range changes {
			if c.Label != l {
				continue
			}
			if !strings.EqualFold(c.Login, untrusted) {
				present, decided = c.Added, true
			} else if !decided {
				// Before this account's first change the label was in the opposite state;
				// a later change by someone else replaces it.
				present, decided = !c.Added, true
			}
		}
		if present {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return out
}
