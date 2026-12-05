// Package prflow connects poller inputs to claims. All effects stay in the caller's transaction;
// the outbox delivers GitHub writes and the dispatcher acts on cleanup requests after commit.
package prflow

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/poller"
)

// Register installs the lifecycle handlers and the issue-mirror observer before the poll loop
// starts. IssueComment remains available to the commands consumer. Service startup is.
func Register(p *poller.Poller, service *claims.Service) {
	h := &handler{claims: service}
	if p.Handlers == nil {
		p.Handlers = map[poller.Kind]poller.Handler{}
	}
	for _, kind := range []poller.Kind{poller.PullOpened, poller.PullMerged, poller.PullClosed} {
		p.Handlers[kind] = h
	}
	p.IssuesMirrored = func(ctx context.Context, tx pgx.Tx, repo github.Repo, numbers []int) error {
		return service.ObserveChangesRequested(ctx, tx, string(repo), numbers)
	}
	p.PullMirrored = func(ctx context.Context, tx pgx.Tx, repo github.Repo, pr github.Pull) error {
		if pr.State != "open" || pr.MergedAt != nil {
			return nil
		}
		return h.Handle(ctx, tx, poller.Event{Kind: poller.PullOpened,
			SourceID: fmt.Sprintf("%s:pr:%d:%s", repo, pr.Number, poller.PullOpened),
			Repo:     repo, Number: pr.Number, Pull: &pr})
	}
}

type handler struct{ claims *claims.Service }

func (h *handler) Handle(ctx context.Context, tx pgx.Tx, event poller.Event) error {
	repo := string(event.Repo)
	if event.Kind == poller.PullReview {
		return nil // Only the owner's issue label requests changes.
	}
	if event.Pull == nil {
		return errors.New("prflow: lifecycle event without a pull")
	}
	body, branch := event.Pull.Body, event.Pull.Head.Ref
	numbers := closingIssues(repo, body)
	// Once linked, an edit of the PR description must not strand its claim.
	rows, err := tx.Query(ctx, `select issue from claims where repo=$1 and pull_number=$2 and closed_at is null`, repo, event.Number)
	if err != nil {
		return err
	}
	linked, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return err
	}
	numbers = append(numbers, linked...)
	slices.Sort(numbers)
	for _, n := range slices.Compact(numbers) {
		p := claims.Pull{Repo: repo, Issue: n, Number: event.Number, Branch: branch, HeadRepo: event.Pull.Head.Repo.FullName, Cause: event.SourceID}
		switch event.Kind {
		case poller.PullOpened:
			err = h.claims.OpenPull(ctx, tx, p)
		case poller.PullMerged:
			err = h.claims.MergePull(ctx, tx, p)
		case poller.PullClosed:
			err = h.claims.ClosePull(ctx, tx, p)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var closingReference = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+(?:https://github\.com/([a-z0-9_.-]+/[a-z0-9_.-]+)/issues/|([a-z0-9_.-]+/[a-z0-9_.-]+)?#)([0-9]+)(?:$|[\s,.;!?)])`)

// ClosingIssues is the issues a pull request's body closes (Closes #n, Fixes owner/repo#n, ...).
func ClosingIssues(repo, body string) []int { return closingIssues(repo, body) }

// Only explicit closing keywords count, and qualified references must name this repository.
func closingIssues(repo, body string) []int {
	var numbers []int
	for _, m := range closingReference.FindAllStringSubmatch(prose(body), -1) {
		qualified := m[1] + m[2]
		if qualified != "" && !strings.EqualFold(qualified, repo) {
			continue
		}
		if n, err := strconv.Atoi(m[3]); err == nil && n > 0 {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	return slices.Compact(numbers)
}

// prose masks Markdown code and block quotes before looking for closing keywords.
// Fence length/character and inline delimiter runs must match, so examples stay inert.
func prose(body string) string {
	var out strings.Builder
	var fence byte
	var fenceLen int
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, ">") {
			out.WriteByte(0)
			out.WriteByte('\n')
			continue
		}
		run := 0
		if len(trimmed) > 0 && (trimmed[0] == '`' || trimmed[0] == '~') {
			for run < len(trimmed) && trimmed[run] == trimmed[0] {
				run++
			}
		}
		if fence != 0 {
			out.WriteByte(0)
			if run >= fenceLen && trimmed[0] == fence && strings.TrimSpace(trimmed[run:]) == "" {
				fence = 0
			}
		} else if run >= 3 && (trimmed[0] == '~' || !strings.Contains(trimmed[run:], "`")) {
			out.WriteByte(0)
			fence, fenceLen = trimmed[0], run
		} else {
			out.WriteString(line)
		}
		out.WriteByte('\n')
	}
	body = out.String()
	out.Reset()
	for i := 0; i < len(body); {
		if body[i] != '`' {
			out.WriteByte(body[i])
			i++
			continue
		}
		start := i
		for i < len(body) && body[i] == '`' {
			i++
		}
		width := i - start
		end := i
		found := false
		for end < len(body) {
			if body[end] != '`' {
				end++
				continue
			}
			runStart := end
			for end < len(body) && body[end] == '`' {
				end++
			}
			if end-runStart == width {
				found = true
				break
			}
		}
		if found {
			out.WriteByte(0) // Do not join a keyword before code with a reference after it.
			i = end
		} else {
			out.WriteString(body[start:i]) // An unmatched delimiter is ordinary prose.
		}
	}
	return out.String()
}
