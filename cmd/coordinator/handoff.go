package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/runner"
)

// handoff is a claim waiting for a maintainer's push.
type handoff struct {
	repo, agent, branch, sha, title string
	issue, pull                     int                                                                       // pull: the open pull request a fix round's commit goes to; 0 for a first round's
	public                          bool                                                                      // a public repository: checked before the push; no agent's name in the pull request
	check                           func(ctx context.Context, checkout string, refs []runner.PushedRef) error // public only
}

// handoffPush pushes a worker's handed-off branch as the owner and opens its pull request (a fix round's commit goes to the open one):
// `coordinator handoff-push <repo> <issue>`, from the coordinator's checkout. The claim, its branch and commit come from the deployment's
// database; the checkout from the runner's file. The pull request is paired with the claim by
// prflow, as a worker's own would be.
func handoffPush(ctx context.Context, path, runnerPath, repo, issue string) error {
	n, err := strconv.Atoi(strings.TrimPrefix(issue, "#"))
	if err != nil || n <= 0 {
		return fmt.Errorf("handoff-push: %q is not an issue number", issue)
	}
	rc, err := config.LoadRunner(runnerPath)
	if err != nil {
		return err
	}
	checkout, ok := rc.Checkouts[repo]
	if !ok {
		return fmt.Errorf("handoff-push: the runner has no checkout of %s", repo)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	s, err := deploymentStoreOf(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	h := handoff{repo: repo, issue: n, public: cfg.Tracker.GitHub.IsPublic(repo)}
	err = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select c.agent, coalesce(c.branch, ''), c.handoff_sha, coalesce(i.title, ''), case when c.handoff_waiting then coalesce(c.pull_number, 0) else 0 end
			  from claims c left join issues i on i.repo = c.repo and i.number = c.issue
			 where c.repo = $1 and c.issue = $2 and c.closed_at is null
			   and ((c.state = 'review' and c.handoff_at is not null and c.pull_number is null)
			        or (c.handoff_waiting and c.pull_number is not null))`, repo, n).Scan(&h.agent, &h.branch, &h.sha, &h.title, &h.pull)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("handoff-push: %s#%d has no commit waiting for a maintainer's push", repo, n)
	}
	if err != nil {
		return err
	}
	h.check = func(ctx context.Context, checkout string, refs []runner.PushedRef) error {
		url, err := runner.Exec(ctx, nil, "git", "-C", checkout, "remote", "get-url", "--push", "origin")
		if err != nil {
			return err
		}
		return runner.PushCheck(rc.PushCheck).Check(ctx, checkout, strings.TrimSpace(string(url)), refs)
	}
	url, err := pushHandoff(ctx, runner.Exec, checkout, h)
	if err == nil {
		fmt.Println(url)
	}
	return err
}

// pushHandoff checks in git what the worker said (its branch is at the commit, and the commit
// changes .github/workflows against the base), pushes that commit to the branch on GitHub as the
// owner, and opens the pull request unless one is open. Nothing else is pushed.
func pushHandoff(ctx context.Context, run runner.Run, checkout string, h handoff) (string, error) {
	git := func(args ...string) (string, error) {
		out, err := run(ctx, nil, "git", append([]string{"-C", checkout}, args...)...)
		return strings.TrimSpace(string(out)), err
	}
	if h.branch == "" {
		return "", errors.New("handoff-push: the claim has no branch")
	}
	head, err := git("rev-parse", "--verify", "refs/heads/"+h.branch+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("handoff-push: the branch %s is not in %s: %w", h.branch, checkout, err)
	}
	if head != h.sha {
		return "", fmt.Errorf("handoff-push: the branch %s is at %s, not at the handed-off commit %s; ask the worker, or push by hand",
			h.branch, head, h.sha)
	}
	if _, err := git("fetch", "-q", "origin"); err != nil {
		return "", err
	}
	base, err := git("symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", fmt.Errorf("handoff-push: the base branch of %s: %w", checkout, err)
	}
	// --no-renames: a workflow moved out of the folder still names its old path.
	files, err := git("diff", "--no-renames", "--name-only", base+"..."+h.sha)
	if err != nil {
		return "", err
	}
	if !claims.TouchesWorkflows(strings.Split(files, "\n")) {
		return "", fmt.Errorf("handoff-push: %s changes nothing under %s against %s; the worker pushes it itself", h.sha, claims.Workflows, base)
	}
	commits, err := git("log", "--format=- %s", base+".."+h.sha)
	if err != nil {
		return "", err
	}
	if h.public {
		ref := "refs/heads/" + h.branch
		if err := h.check(ctx, checkout, []runner.PushedRef{{LocalRef: ref, LocalSHA: h.sha, RemoteRef: ref}}); err != nil {
			return "", fmt.Errorf("handoff-push: not pushed, %s#%d would publish:\n%w", h.repo, h.issue, err)
		}
	}
	if _, err := git("push", "origin", h.sha+":refs/heads/"+h.branch); err != nil {
		return "", err
	}
	if h.pull != 0 { // a fix round's commit: the pull request is open already
		return fmt.Sprintf("https://github.com/%s/pull/%d", h.repo, h.pull), nil
	}
	title := fmt.Sprintf("#%d: %s", h.issue, h.title)
	body := fmt.Sprintf("Closes #%d\n\nAgent: %s\n\nA maintainer pushed this branch for the worker: it changes %s, which the "+
		"worker token may not push.\n\nCommits:\n%s\n", h.issue, h.agent,
		strings.TrimSuffix(claims.Workflows, "/"), commits)
	if h.public {
		// The pull request template's sections, naming no agent or token.
		body = fmt.Sprintf("Closes #%d\n\n## Summary\nThe change #%d asks for; the commits below say what each does. It "+
			"changes %s, so a maintainer pushed this branch.\n\n%s\n\n## Why\nAs in #%d.\n\n## How to use\nAs in #%d.\n\n"+
			"## Tests\nThe repository's checks run on this pull request; the review follows.\n\n## Breaking changes\n"+
			"None known; the review checks.\n\n## Changelog\n- as in #%d\n", h.issue, h.issue,
			strings.TrimSuffix(claims.Workflows, "/"), commits, h.issue, h.issue, h.issue)
	}
	out, err := run(ctx, nil, "gh", "pr", "create", "--repo", h.repo, "--head", h.branch,
		"--base", strings.TrimPrefix(base, "origin/"), "--title", title, "--body", body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
