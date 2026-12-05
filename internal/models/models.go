// Package models chooses the model a worker session runs on (DESIGN
// §9): the issue's own Model field when it names a model of the session's provider, else the
// first rule of the policy that matches the provider, the issue's type and its size, else the
// tool's default (no flag).
package models

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Rule is one line of the policy table. An empty Type or Size matches any. Model "default" (or
// empty) leaves the tool's own default; Effort may be empty.
type Rule struct {
	Provider string `json:"provider"`
	Type     string `json:"type,omitempty"`
	Size     string `json:"size,omitempty"`
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
}

// Policy is the table, read top to bottom.
type Policy []Rule

// Choice is what a session runs on, and where it came from: "issue", "policy" or "default".
type Choice struct {
	Model  string // "" for the tool's default
	Effort string // "" for the tool's default
	From   string
}

var (
	providers = []string{"claude", "codex"}
	types     = []string{"feature", "bug", "chore"}
	sizes     = []string{"S", "M", "L"}
	// Efforts each tool accepts (claude --effort; Codex's reasoning effort).
	efforts = map[string][]string{
		"claude": {"low", "medium", "high", "xhigh", "max"},
		// Codex's app server takes any level its model advertises; these are the ones seen.
		"codex": {"none", "minimal", "low", "medium", "high", "xhigh"},
	}
)

// Check says what is wrong with the table.
func (p Policy) Check() error {
	var errs []error
	for i, r := range p {
		at := fmt.Sprintf("rule %d", i+1)
		if !slices.Contains(providers, r.Provider) {
			errs = append(errs, fmt.Errorf("%s: provider %q is not claude or codex", at, r.Provider))
			continue
		}
		if r.Type != "" && !slices.Contains(types, r.Type) {
			errs = append(errs, fmt.Errorf("%s: type %q is not feature, bug or chore", at, r.Type))
		}
		if r.Size != "" && !slices.Contains(sizes, r.Size) {
			errs = append(errs, fmt.Errorf("%s: size %q is not S, M or L", at, r.Size))
		}
		if r.Model == "" {
			errs = append(errs, fmt.Errorf("%s: model is required (\"default\" for the tool's own)", at))
		} else if r.Model != "default" && Provider(r.Model) != r.Provider {
			errs = append(errs, fmt.Errorf("%s: model %q is not a %s model", at, r.Model, r.Provider))
		}
		if r.Effort != "" && !slices.Contains(efforts[r.Provider], r.Effort) {
			errs = append(errs, fmt.Errorf("%s: effort %q is not one of %s", at, r.Effort, strings.Join(efforts[r.Provider], ", ")))
		}
	}
	return errors.Join(errs...)
}

// safe is what a model name may hold: it reaches a worker's command line, and the issue's Model
// field is free text.
var safe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// Provider names the tool a model belongs to, "" when it cannot tell (or the name is not safe):
// Claude's aliases and claude-* names, Codex's gpt-* and o-series names.
func Provider(model string) string {
	m := strings.TrimSpace(model)
	if !safe.MatchString(m) { // on the name as given: only ASCII reaches a command line
		return ""
	}
	m = strings.ToLower(m)
	switch {
	case m == "opus" || m == "sonnet" || m == "haiku" || m == "fable" || strings.HasPrefix(m, "claude-"):
		return "claude"
	case strings.HasPrefix(m, "gpt-") || codexO.MatchString(m) || strings.HasPrefix(m, "codex-"):
		return "codex"
	}
	return ""
}

var codexO = regexp.MustCompile(`^o[0-9]+(-|$)`)

// Choose picks the model for a session of provider on an issue of that type and size, whose
// form's Model field says issueModel ("" when empty).
func (p Policy) Choose(provider, typ, size, issueModel string) Choice {
	var rule *Rule
	for i, r := range p {
		if r.Provider == provider && (r.Type == "" || r.Type == typ) && (r.Size == "" || r.Size == size) {
			rule = &p[i]
			break
		}
	}
	if m := strings.TrimSpace(issueModel); m != "" && Provider(m) == provider {
		c := Choice{Model: m, From: "issue"}
		if rule != nil {
			c.Effort = rule.Effort // the issue names the model; the policy still sets the effort
		}
		return c
	}
	if rule == nil {
		return Choice{From: "default"}
	}
	c := Choice{Model: rule.Model, Effort: rule.Effort, From: "policy"}
	if c.Model == "default" {
		c.Model = ""
	}
	return c
}

// field matches a form section's answer: the last "### <name>" heading at the start of a line,
// its answer alone on the next non-empty line (as intake writes it and GitHub's form renders it).
func field(name string) *regexp.Regexp {
	// The answer may not start with '#': an empty section is followed by the next heading.
	return regexp.MustCompile(`(?m)^### ` + regexp.QuoteMeta(name) + `[ \t\r]*\n(?:[ \t\r]*\n)*[ \t]*([^#\s][^\r\n]*?)[ \t\r]*$`)
}

var modelField, typeField = field("Model"), field("Type")

// Field is a form section's answer in an issue body, "" when absent or "_No response_".
func Field(body, name string) string {
	re := modelField
	switch name {
	case "Model":
	case "Type":
		re = typeField
	default:
		re = field(name)
	}
	all := re.FindAllStringSubmatch(body, -1)
	if len(all) == 0 {
		return ""
	}
	v := all[len(all)-1][1]
	if v == "_No response_" {
		return ""
	}
	return v
}

// Record stores the choice on the session, so the ledger and the status page show what each
// session ran on.
func Record(ctx context.Context, tx pgx.Tx, sessionID string, c Choice) error {
	tag, err := tx.Exec(ctx, `update sessions set model = nullif($2, ''), effort = nullif($3, ''), model_from = $4
		 where id = $1::uuid`, sessionID, c.Model, c.Effort, c.From)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("models: no session %s", sessionID)
	}
	return err
}
