// Package commands handles the owner's commands, written as comments on an issue
// (DESIGN §10): /approve, /ready, /reject, /assign claude|codex, /release, /urgent,
// /split-ok, /dup-ok, /dup-of #n. A command is the first word of a line of the comment, and a /spec goes on over the lines after it, up to a blank line, a command or a code block; each comment is
// handled once (the poller's inbox, by comment id; a command added by editing a comment later is
// not seen) and answered with one comment. Only the owner's comments count: anyone else's, and the
// coordinator's own (marked), are not commands. That rests on the workers having a GitHub identity
// of their own (the machine user): a token that logs in as the owner could command too.
// /urgent labels the issue urgent. On a pull request the review stage reviewed: /uphold n,
// /drop n, /spec <text>, /review.
package commands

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
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/splits"
)

// Handler turns the owner's issue comments into commands.
type Handler struct {
	Claims *claims.Service
	Owner  string            // the owner's GitHub login: only their comments count
	Agents map[string]string // /assign's provider → the agent that takes its work (the dispatcher's worker)
}

// Register makes h the poller's handler of issue comments.
func Register(p *poller.Poller, h *Handler) {
	if p.Handlers == nil {
		p.Handlers = map[poller.Kind]poller.Handler{}
	}
	p.Handlers[poller.IssueComment] = h
	p.Handlers[poller.PullComment] = h // the review stage's commands only
}

// Command is one command of a comment.
type Command struct {
	Name string // approve, reject, assign, release, split-ok, dup-ok, dup-of
	Arg  string // assign: the provider; dup-of: the issue number
}

// line is a command and the rest of its line. A command that takes one word, or nothing, is
// answered when more follows it, never skipped.
var line = regexp.MustCompile(`^/([A-Za-z-]+)(?:[ \t]+(\S.*?))?[ \t]*$`)

// specLine is /spec and the rest of its line, the owner's amendment of the issue. The amendment
// goes on over the lines that follow, up to a blank line, a command or a code block.
var specLine = regexp.MustCompile(`(?i)^/spec[ \t]+(\S.*?)[ \t]*$`)

// Parse finds the commands of a comment: lines that are only a command (and its argument),
// written as prose. Lines in a fenced code block, indented code (four spaces or a tab) and quotes
// are examples, never commands; anything else is conversation.
func Parse(body string) []Command {
	var out []Command
	scan(lines(body), func(c Command, _, _ int) { out = append(out, c) })
	return out
}

// WithoutReviewerNotes is body without its `/spec reviewer: ...` commands, which are not for the
// worker.
func WithoutReviewerNotes(body string) string {
	all := lines(body)
	drop := make([]bool, len(all))
	found := false
	scan(all, func(c Command, from, to int) {
		if c.Name == "spec" && reviews.ForReviewerOnly(c.Arg) {
			for i := from; i <= to; i++ {
				drop[i], found = true, true
			}
		}
	})
	if !found {
		return body
	}
	var kept []string
	for i, l := range all {
		if !drop[i] {
			kept = append(kept, l)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func lines(body string) []string { return strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") }

// scan calls found for each command, with the first and last of the lines it takes.
func scan(lines []string, found func(c Command, from, to int)) {
	fenced := false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || isCode(l) {
			continue
		}
		if m := specLine.FindStringSubmatch(t); m != nil {
			text, from := m[1], i
			for i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next == "" || line.MatchString(next) || strings.HasPrefix(next, "```") ||
					strings.HasPrefix(next, "~~~") || isCode(lines[i+1]) {
					break
				}
				text += "\n" + next
				i++
			}
			found(Command{Name: "spec", Arg: text}, from, i)
		} else if m := line.FindStringSubmatch(t); m != nil {
			found(Command{Name: strings.ToLower(m[1]), Arg: m[2]}, i, i)
		}
	}
}

// isCode: an indented line is an example, never a command.
func isCode(l string) bool { return strings.HasPrefix(l, "    ") || strings.HasPrefix(l, "\t") }

// issueCommands are the commands that act on an issue; a pull request's comment never carries
// them out. Any other name on a pull request is the review stage's, or unknown and answered as such.
var issueCommands = []string{"approve", "ready", "reject", "assign", "release", "urgent", "split-ok", "dup-ok", "dup-of"}

// takesNothing are the issue commands that accept no words after them.
var takesNothing = []string{"approve", "ready", "reject", "release", "urgent", "split-ok", "dup-ok"}

// extraWords answers a command that takes nothing but has words after it; "" when there are none.
func extraWords(cmd Command) string {
	if cmd.Arg == "" || !slices.Contains(takesNothing, cmd.Name) {
		return ""
	}
	return fmt.Sprintf("`/%s %s`: `/%s` takes nothing after it; not done.", cmd.Name, cmd.Arg, cmd.Name)
}

// onPull answers an issue command written on a pull request: never carried out, never silent.
func onPull(cmd Command) string {
	if a := extraWords(cmd); a != "" {
		return a
	}
	return fmt.Sprintf("`%s`: `/%s` acts on an issue; say it on the issue, not on a pull request. Not done.",
		strings.TrimSpace("/"+cmd.Name+" "+cmd.Arg), cmd.Name)
}

// Handle applies the comment's commands in the poller's transaction (no I/O: outbox writes only).
func (h *Handler) Handle(ctx context.Context, tx pgx.Tx, e poller.Event) error {
	c := e.Comment
	if c == nil || strings.Contains(c.Body, "<!-- coordinator:") {
		return nil
	}
	cmds := Parse(c.Body)
	if len(cmds) == 0 || h.Owner == "" || !strings.EqualFold(c.User.Login, h.Owner) {
		return nil // conversation, or not the owner's: not a command
	}
	repo, issue := string(e.Repo), e.Number
	var answers []string
	closed := false // one close per comment (/reject, /dup-of): both use the comment's close key
	for _, cmd := range cmds {
		if closed && (cmd.Name == "reject" || cmd.Name == "dup-of") {
			answers = append(answers, fmt.Sprintf("`/%s`: one closing command per comment; this one is not done.", cmd.Name))
			continue
		}
		var answer string
		var err error
		if e.Kind == poller.PullComment && slices.Contains(issueCommands, cmd.Name) {
			answer = onPull(cmd)
		} else {
			answer, err = h.apply(ctx, tx, repo, issue, c.ID, cmd, &closed)
		}
		if err != nil {
			return fmt.Errorf("/%s on %s#%d: %w", cmd.Name, repo, issue, err)
		}
		if answer != "" { // empty: answered later, in a comment of its own
			answers = append(answers, answer)
		}
	}
	if len(answers) == 0 {
		return nil
	}
	since := c.CreatedAt
	if since.IsZero() {
		since = c.UpdatedAt
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Key: fmt.Sprintf("cmd:%s:%d:reply", repo, c.ID),
		Payload: outbox.Comment{Body: "- " + strings.Join(answers, "\n- "), Since: &since}})
}

func (h *Handler) apply(ctx context.Context, tx pgx.Tx, repo string, issue int, comment int64, cmd Command, closed *bool) (string, error) {
	switch cmd.Name {
	case "uphold", "drop", "spec", "review":
		return h.review(ctx, tx, repo, issue, comment, cmd)
	}
	if !slices.Contains(issueCommands, cmd.Name) { // answered whatever the target is: a pull request is no mirrored issue
		return fmt.Sprintf("`/%s`: not a command. The commands: /approve, /reject, /assign claude|codex, /release, /urgent, "+
			"/split-ok, /dup-ok, /dup-of #n; on a reviewed pull request /uphold n, /drop n, /spec <text>, /review.", cmd.Name), nil
	}
	var node, status string
	var open bool
	var labels []string
	err := tx.QueryRow(ctx, `select i.node_id, i.state = 'open', coalesce(b.fields->'Status'->>'Name', ''), i.labels
		  from issues i left join board_items b on b.board = $3 and b.repo = i.repo and b.number = i.number
		 where i.repo = $1 and i.number = $2 and not i.is_pr`, repo, issue, h.Claims.BoardKey()).Scan(&node, &open, &status, &labels)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Sprintf("`/%s`: this issue is not in the coordinator's mirror yet; try again in a minute.", cmd.Name), nil
	}
	if err != nil {
		return "", err
	}
	if a := extraWords(cmd); a != "" {
		return a, nil
	}
	// The open claim, if any: its id, agent, state and pull request.
	var claimID, claimAgent, claimState string
	var pull *int
	err = tx.QueryRow(ctx, `select id::text, agent, state, pull_number from claims where repo = $1 and issue = $2 and closed_at is null`,
		repo, issue).Scan(&claimID, &claimAgent, &claimState, &pull)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// inReview: a claim whose pull request is open is ended with its pull request, not by a
	// command (its worktree and branch would be left to a pull request nobody holds).
	// A claim handed off for a maintainer's push has no pull request yet: it is ended by the
	// command as a working claim is.
	inReview := func() (string, bool) {
		if claimState != "review" || pull == nil {
			return "", false
		}
		pr := fmt.Sprintf("its pull request #%d", *pull)
		return fmt.Sprintf("`/%s`: the claim of `%s` is in review: close %s first (the claim goes with it), then say `/%s` again.",
			cmd.Name, h.Claims.Who(repo, claimAgent), pr, cmd.Name), true
	}
	// closeIssue closes the issue (after giving back its working claim) and keeps it out of Todo.
	closeIssue := func(reason, why string) (string, error) {
		note := ""
		if claimID != "" {
			if err := h.Claims.CloseForEvent(ctx, tx, claimID, "released", why, true); err != nil {
				return "", err
			}
			note = " Its claim is closed and its session ended."
		}
		done, err := h.Claims.StatusWrite(repo, issue, node, "Done")
		if err != nil {
			return "", err
		}
		*closed = true
		return note, outbox.Enqueue(ctx, tx,
			outbox.Write{Repo: repo, Issue: issue, Key: fmt.Sprintf("cmd:%s:%d:close", repo, comment),
				Payload: outbox.IssueState{State: "closed", Reason: reason}}, done)
	}
	switch cmd.Name {
	case "approve":
		switch {
		case !open:
			return "`/approve`: the issue is closed; nothing to do.", nil
		case claimID != "":
			return fmt.Sprintf("`/approve`: `%s` is already working on it; nothing to do.", h.Claims.Who(repo, claimAgent)), nil
		case status != "" && status != "Backlog":
			return fmt.Sprintf("`/approve`: the issue is in %s, not Backlog; nothing to do.", status), nil
		}
		w, err := h.Claims.StatusWrite(repo, issue, node, "Todo")
		if err != nil {
			return "", err
		}
		return "`/approve`: Status set to Todo; an agent may take it.", outbox.Enqueue(ctx, tx, w)
	case "ready":
		//: the owner's approval for Todo, recorded; claim_next takes the issue in its next
		// round, without the grace for unassigned issues.
		switch {
		case !open:
			return "`/ready`: the issue is closed; not done.", nil
		case claimID != "":
			return fmt.Sprintf("`/ready`: `%s` is already working on it; nothing changed.", h.Claims.Who(repo, claimAgent)), nil
		case slices.Contains(labels, "who:human-only"):
			return "`/ready`: the issue is for a human only (`who:human-only`); no agent takes it, so it is not marked ready.", nil
		case slices.Contains(labels, "needs-template"):
			return "`/ready`: the issue does not follow the Task form yet (`needs-template`); fix it, then say `/ready` again.", nil
		}
		if why, err := claims.HeldByForm(ctx, tx, h.Claims.BoardKey(), repo, issue); err != nil || why != "" {
			if err != nil {
				return "", err
			}
			return "`/ready`: no agent would take it: " + why + "; not marked ready.", nil
		}
		ref := fmt.Sprintf("https://github.com/%s/issues/%d#issuecomment-%d", repo, issue, comment)
		switch {
		case status == "Todo":
			// Moved without an approval, or its approval no longer counts: recorded now.
			approved, err := claims.Approved(ctx, tx, h.Claims.BoardKey(), repo, issue)
			if err != nil {
				return "", err
			}
			if approved {
				return "`/ready`: the issue is in Todo with the owner's approval already; nothing changed.", nil
			}
			return "`/ready`: the issue is in Todo already; the owner's approval is recorded now: an agent may take it in the next round (no grace).",
				claims.MarkReadyInTodo(ctx, tx, h.Claims.BoardKey(), repo, issue, "ready-command", ref)
		case status != "" && status != "Backlog":
			return fmt.Sprintf("`/ready`: the issue is in %s, not Backlog; nothing changed.", status), nil
		}
		// Said again before the board shows the first one's move: nothing more.
		marked, err := claims.ApprovalOnItsWay(ctx, tx, h.Claims.BoardKey(), repo, issue)
		if err != nil {
			return "", err
		}
		if marked {
			return "`/ready`: already marked ready; the move to Todo is on its way; nothing changed.", nil
		}
		w, err := h.Claims.StatusWrite(repo, issue, node, "Todo")
		if err != nil {
			return "", err
		}
		if err := outbox.Enqueue(ctx, tx, w); err != nil {
			return "", err
		}
		return "`/ready`: Status set to Todo with the owner's approval; an agent may take it in the next round (no grace).",
			claims.MarkReady(ctx, tx, repo, issue, "ready-command", ref)
	case "reject":
		if a, ok := inReview(); ok {
			return a, nil
		}
		note, err := closeIssue("not_planned", "The owner rejected this issue (/reject); the claim is closed.")
		return "`/reject`: closing the issue as not planned." + note, err
	case "assign":
		agent := h.Agents[cmd.Arg]
		switch {
		case agent == "":
			return fmt.Sprintf("`/assign %s`: unknown; use `/assign claude` or `/assign codex`.", cmd.Arg), nil
		case claimID != "" && claimAgent == agent:
			return fmt.Sprintf("`/assign %s`: `%s` is already working on it.", cmd.Arg, h.Claims.Who(repo, agent)), nil
		case claimID != "":
			return fmt.Sprintf("`/assign %s`: `%s` is working on it; say `/release` first, then `/assign %s`.", cmd.Arg, h.Claims.Who(repo, claimAgent), cmd.Arg), nil
		}
		reply := fmt.Sprintf("`/assign %s`: assigned to `%s` (label `owner:%s`); it takes it before unassigned work.", cmd.Arg, agent, agent)
		if h.Claims.IsPublic(repo) {
			reply = fmt.Sprintf("`/assign %s`: assigned; it is taken before unassigned work.", cmd.Arg)
		}
		return reply,
			outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.LabelGroup{Prefix: "owner:", Value: "owner:" + agent}})
	case "release":
		if claimID == "" {
			return "`/release`: no open claim on this issue; nothing to do.", nil
		}
		if a, ok := inReview(); ok {
			return a, nil
		}
		return "`/release`: the claim is closed and its session ended; the issue is back in Todo.",
			h.Claims.CloseForEvent(ctx, tx, claimID, "released", "The owner released this issue (/release); the issue is back in Todo.", true)
	case "dup-ok":
		return "`/dup-ok`: not a duplicate; `possible-duplicate` removed.",
			outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "possible-duplicate", Present: false}})
	case "dup-of":
		n, err := strconv.Atoi(strings.TrimPrefix(cmd.Arg, "#"))
		if err != nil || n <= 0 || n == issue {
			return fmt.Sprintf("`/dup-of %s`: give the original as `/dup-of #<n>`.", cmd.Arg), nil
		}
		var known bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from issues where repo = $1 and number = $2 and not is_pr)`,
			repo, n).Scan(&known); err != nil {
			return "", err
		}
		if !known {
			return fmt.Sprintf("`/dup-of #%d`: #%d is not an issue of this repository the coordinator knows.", n, n), nil
		}
		if a, ok := inReview(); ok {
			return a, nil
		}
		// Closed as not planned: the reply's "Duplicate of #n" is what GitHub links as a duplicate.
		note, err := closeIssue("not_planned", fmt.Sprintf("The owner marked this issue a duplicate of #%d (/dup-of).", n))
		return fmt.Sprintf("`/dup-of #%d`: closing this issue. Duplicate of #%d.%s", n, n, note), err
	case "split-ok":
		//: the proposed split is created by a leader part through intake.
		return splits.Approve(ctx, tx, h.Claims.BoardKey(), repo, issue)
	case "urgent":
		//: the label makes it go first and lets it use the budget up to the urgent limit; a
		// routine session is paused for it if every place is taken.
		if !open {
			return "`/urgent`: the issue is closed; nothing to do.", nil
		}
		writes := []outbox.Write{{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "urgent", Present: true}}}
		note := ""
		move := claimID == "" && (status == "" || status == "Backlog")
		if move {
			// An approved move not shown yet is left to arrive: a second write would overtake it.
			approved, err := claims.ApprovalOnItsWay(ctx, tx, h.Claims.BoardKey(), repo, issue)
			if err != nil {
				return "", err
			}
			if approved {
				move, note = false, " It is on its way to Todo with the owner's approval."
			}
		}
		if move {
			todo, err := h.Claims.StatusWrite(repo, issue, node, "Todo")
			if err != nil {
				return "", err
			}
			writes = append(writes, todo)
			note = " Status set to Todo."
		}
		if claimID != "" {
			note = fmt.Sprintf(" `%s` is already working on it.", h.Claims.Who(repo, claimAgent))
		}
		return "`/urgent`: labelled `urgent`: it goes first, may use the budget up to the urgent limit, and a routine " +
			"session is paused for it if every place is taken." + note, outbox.Enqueue(ctx, tx, writes...)
	}
	return "", fmt.Errorf("issue command /%s has no handler", cmd.Name)
}

// review applies the owner's word on a pull request's independent review, written on the
// pull request or on its issue.
func (h *Handler) review(ctx context.Context, tx pgx.Tx, repo string, number int, comment int64, cmd Command) (string, error) {
	var pull int
	err := tx.QueryRow(ctx, `select pull_number from claims where repo = $1 and closed_at is null and pull_number is not null
		and (pull_number = $2 or issue = $2) order by opened_at desc limit 1`, repo, number).Scan(&pull)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Sprintf("`/%s`: no open worker pull request here; nothing to do.", cmd.Name), nil
	}
	if err != nil {
		return "", err
	}
	if (cmd.Name == "uphold" || cmd.Name == "drop") && cmd.Arg == "" {
		return fmt.Sprintf("`/%s`: name the finding, as `/%s 3`.", cmd.Name, cmd.Name), nil
	}
	if (cmd.Name == "uphold" || cmd.Name == "drop") && strings.ContainsAny(cmd.Arg, " \t") {
		return fmt.Sprintf("`/%s %s`: `/%s` takes the finding alone, as `/%s 3`; a reason goes in a comment of its own. Not done.",
			cmd.Name, cmd.Arg, cmd.Name, cmd.Name), nil
	}
	if cmd.Name == "review" && cmd.Arg != "" {
		return "`/review " + cmd.Arg + "`: `/review` takes nothing after it; not done.", nil
	}
	return reviews.Owner(ctx, tx, repo, pull, cmd.Name, cmd.Arg,
		fmt.Sprintf("https://github.com/%s/issues/%d#issuecomment-%d", repo, number, comment))
}
