// Package intake decides whether a task may enter the board and records its GitHub writes.
package intake

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Task is the Task issue form, plus its title, destination and relationships.
type Task struct {
	RequestID    string   `json:"request_id" jsonschema:"a fresh random UUID you make for this task (like 3f2b8c1e-5a7d-4e0f-9b21-6c4d8e2a1f37, not a name), reused only when you retry this same submission"`
	Repository   string   `json:"repository" jsonschema:"Watched owner/repo"`
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	Context      string   `json:"context"`
	Requirements string   `json:"requirements,omitempty"`
	DoneWhen     string   `json:"done_when"`
	NotInScope   string   `json:"not_in_scope"`
	Touches      string   `json:"touches,omitempty" jsonschema:"the paths the change will touch, one per line or comma (internal/outbox/, web/src/); empty is the whole repository: nothing runs beside it"`
	BlockedBy    string   `json:"blocked_by" jsonschema:"none or comma-separated references: #12, owner/repo#12, request:<uuid> for a pending task"`
	Type         string   `json:"type"`
	Size         string   `json:"size"`
	Who          string   `json:"who"`
	Prefers      string   `json:"prefers,omitempty"`
	Model        string   `json:"model,omitempty"`
	Layer        string   `json:"layer,omitempty" jsonschema:"For a project split into a public core and a private site: core, site, both or not sure (optional)"`
	Parent       string   `json:"parent,omitempty" jsonschema:"Optional parent issue reference"`
	SubIssues    []string `json:"sub_issues,omitempty" jsonschema:"Existing issue references to attach as children; required for size L"`
	Status       string   `json:"status,omitempty" jsonschema:"Backlog (default); Todo only with ready"`
	// Ready carries the owner's approval for Todo: with it the issue is created in Todo and
	// may be claimed at once (no grace). Workers may not pass it.
	Ready *Ready `json:"ready,omitempty" jsonschema:"the owner's approval for Todo: by owner, via (how the approval came: planning session, lead or split-ok) and ref (a link to the owner's words or the /split-ok comment)"`
}

// Ready is the owner's approval of a task for Todo.
type Ready struct {
	By  string `json:"by" jsonschema:"owner"`
	Via string `json:"via" jsonschema:"planning session, lead or split-ok"`
	Ref string `json:"ref" jsonschema:"a link to the owner's words (a GitHub comment or issue)"`
}

var (
	uuidPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	checkbox     = regexp.MustCompile(`(?m)^\s*[-*+] \[[ xX]\] \S`)
	issuePattern = regexp.MustCompile(`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#([1-9][0-9]*)$`)
)

// HasCheckbox says whether text holds a checkbox with text, as Done when must ( checks a
// draft with it before posting it).
func HasCheckbox(s string) bool { return checkbox.MatchString(s) }

func missing(s string) bool {
	return strings.TrimSpace(s) == "" || strings.TrimSpace(s) == "_No response_"
}

func (t *Task) normalize() {
	for _, value := range []*string{&t.Touches, &t.Prefers, &t.Model, &t.Layer, &t.Status} {
		if missing(*value) {
			*value = ""
		}
	}
	if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(t.BlockedBy), "."), "none") {
		t.BlockedBy = "none"
	}
}

func (t Task) validate() string {
	for _, field := range []struct{ name, value string }{
		{"Repository", t.Repository}, {"Title", t.Title}, {"Goal", t.Goal}, {"Context", t.Context},
		{"Done when", t.DoneWhen}, {"Not in scope", t.NotInScope}, {"Blocked by", t.BlockedBy},
		{"Type", t.Type}, {"Size", t.Size}, {"Who", t.Who},
	} {
		if missing(field.value) {
			return "missing required section: " + field.name
		}
	}
	if !checkbox.MatchString(t.DoneWhen) {
		return "Done when must contain at least one checkbox with text"
	}
	for _, field := range []struct {
		name, value string
		options     []string
	}{
		{"Type", t.Type, []string{"feature", "bug", "chore"}},
		{"Size", t.Size, []string{"S", "M", "L"}},
		{"Who", t.Who, []string{"agents may take it", "human only"}},
		{"Prefers", t.Prefers, []string{"", "any", "claude", "codex"}},
		{"Layer", t.Layer, []string{"", "core", "site", "both", "not sure"}},
		{"Status", t.Status, []string{"", "Backlog", "Todo"}},
	} {
		if !slices.Contains(field.options, field.value) {
			return "invalid " + field.name + ": " + field.value
		}
	}
	if t.Ready != nil {
		switch {
		case t.Ready.By != "owner":
			return "ready: by must be owner (only the owner approves for Todo)"
		case !slices.Contains([]string{"planning session", "lead", "split-ok"}, t.Ready.Via):
			return "ready: via must be planning session, lead or split-ok"
		case !strings.HasPrefix(t.Ready.Ref, "https://github.com/") || strings.ContainsAny(t.Ready.Ref, " \t\r\n<>`[]()"):
			return "ready: ref must be one link to the owner's words on GitHub (https://github.com/...)"
		case t.Who == "human only":
			return "ready: a human-only task is not handed to agents; leave ready out"
		case t.Status == "Backlog":
			return "ready with status Backlog: ready means Todo"
		}
	} else if t.Status == "Todo" {
		return "status Todo needs ready (the owner's approval: by, via, ref); without it the issue goes to Backlog"
	}
	if t.Size == "L" && len(t.SubIssues) == 0 {
		return "size L must be split into sub-issues"
	}
	if t.BlockedBy != "none" {
		for _, value := range strings.Split(t.BlockedBy, ",") {
			value = strings.TrimSpace(value)
			if id, ok := strings.CutPrefix(value, "request:"); ok {
				if !uuidPattern.MatchString(id) {
					return "invalid pending task reference: " + value
				}
				if strings.EqualFold(id, t.RequestID) {
					return "dependency cycle: request:" + t.RequestID + " → request:" + t.RequestID
				}
			} else if _, err := parseIssue(value, t.Repository); err != nil {
				return err.Error()
			}
		}
	}
	relations := slices.Clone(t.SubIssues)
	if t.Parent != "" {
		relations = append(relations, t.Parent)
	}
	for _, value := range relations {
		if _, err := parseIssue(value, t.Repository); err != nil {
			return err.Error()
		}
	}
	return ""
}

type issueRef struct {
	Repo   string
	Number int
}

func (r issueRef) String() string { return fmt.Sprintf("%s#%d", r.Repo, r.Number) }

func parseIssue(s, repo string) (issueRef, error) {
	m := issuePattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return issueRef{}, fmt.Errorf("invalid issue reference %q (use #12 or owner/repo#12)", s)
	}
	if m[1] != "" {
		repo = m[1]
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		return issueRef{}, err
	}
	return issueRef{repo, n}, nil
}

func (t Task) body() string {
	var b strings.Builder
	for _, f := range []struct{ name, value string }{
		{"Goal", t.Goal}, {"Context", t.Context}, {"Requirements", t.Requirements}, {"Done when", t.DoneWhen},
		{"Not in scope", t.NotInScope}, {"Blocked by", t.BlockedBy}, {"Type", t.Type}, {"Size", t.Size},
		{"Who", t.Who}, {"Prefers", t.Prefers}, {"Model", t.Model}, {"Layer", t.Layer}, {"Touches", t.Touches},
	} {
		value := f.value
		if missing(value) {
			value = "_No response_"
		}
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", f.name, value)
	}
	return strings.TrimSpace(b.String())
}
