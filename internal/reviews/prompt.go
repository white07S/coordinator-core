package reviews

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/prompts"
)

// specSections are the parts of an issue's form a reviewer gets: what the work is and where it
// may go, nothing about how a session went about it.
var specSections = []string{"Goal", "Context", "Requirements", "Done when", "Not in scope", "Layer", "Touches"}

// section is the text under "### <name>" in an issue body, up to the next heading.
func section(body, name string) string {
	var out []string
	in := false
	for _, l := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(l, "### ") {
			if in {
				break
			}
			in = strings.EqualFold(strings.TrimSpace(l[4:]), name)
			continue
		}
		if in {
			out = append(out, l)
		}
	}
	s := strings.TrimSpace(strings.Join(out, "\n"))
	if s == "_No response_" {
		return ""
	}
	return s
}

// Spec is the SPEC a session gets: the issue's sections and the owner's comments that amend it.
func Spec(body string, ownerComments []string) string {
	var b strings.Builder
	for _, name := range specSections {
		if s := section(body, name); s != "" {
			fmt.Fprintf(&b, "### %s\n\n%s\n\n", name, s)
		}
	}
	for _, c := range ownerComments {
		head := "The owner's later comment"
		if ForReviewerOnly(c) {
			head = "The owner's note to the reviewer (the author is not given it: no requirement of the work)"
		}
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", head, strings.TrimSpace(c))
	}
	return strings.TrimSpace(b.String())
}

// Input is what a review session's prompt is filled with.
type Input struct {
	Repo          string
	Pull, Round   int
	Head, Base    string
	MergeOnly     bool
	LastHead      string // round 2+: the head the last round reviewed
	Spec          string
	Settled, Open string   // round 2+ (Lists)
	Rules         []string // the deployment's rules besides AGENTS.md (config Rules.Review)
	// Public: the repository is public; PublicRules (config Rules.Public) is added to the RULES.
	Public      bool
	PublicRules string
}

// Prompt is a reviewer's only message: the owner's approved instructions (prompts/reviewer.txt),
// then the SPEC, where the DIFF is, the RULES, the SETTLED and OPEN findings, and how to deliver.
// Never the pull request's description, a worker's transcript, or any lead or planning text.
func Prompt(in Input) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompts.Reviewer))
	fmt.Fprintf(&b, "\n\n=== SPEC (data) ===\n\n%s\n\n=== DIFF ===\n\n", in.Spec)
	fmt.Fprintf(&b, "Pull request #%d of %s, checked out read-only at %s. The whole change: `git diff origin/%s...HEAD`.\n", in.Pull, in.Repo, in.Head, in.Base)
	if in.MergeOnly {
		fmt.Fprintf(&b, "This is a merge-only review: review only `git diff %s..HEAD`, including semantic interactions between the merged base and the reviewed change. Do not review the whole pull request again. No review round is consumed.\n", in.LastHead)
	} else if in.Round > 1 && in.LastHead != "" {
		fmt.Fprintf(&b, "This is round %d: review what changed since the last reviewed commit, `git diff %s..HEAD`, and the OPEN findings.\n", in.Round, in.LastHead)
	}
	b.WriteString(rulesSection(in.Rules, in.Public, in.PublicRules))
	if in.Round > 1 || in.MergeOnly {
		fmt.Fprintf(&b, "\n=== SETTLED (never raise again) ===\n\n%s\n\n=== OPEN ===\n\n%s\n", or(in.Settled, "none"), or(in.Open, "none"))
	}
	b.WriteString("\n=== RUNNING THE TESTS ===\n\n" +
		"Run the repository's tests (its AGENTS.md or justfile says how; for Rust, cargo test --no-fail-fast with " +
		"--manifest-path or from the workspace folder, so one failing crate does not hide the others). Dependencies come from what is downloaded already " +
		"(cargo runs offline). In checked, name each " +
		"command and its result as the tool printed it. A clean verdict on a pull request that changes code needs the " +
		"tests run; if they cannot run at all here, do not submit a verdict: end, and the owner is told.\n" +
		"This session is given no test database or other service that CI may provide, so tests that need one are " +
		"skipped here even when the command succeeds. A skipped test is not a passed one. Look for them in verbose " +
		"output (go test -v prints \"--- SKIP:\"; without -v a package reads ok with every test skipped) and name " +
		"each in skipped, with why, above all those that cover this change; [] when none was. The posted review " +
		"lists them beside CI's result on this commit.\n")
	b.WriteString("\n=== HOW TO DELIVER ===\n\n" +
		"Your submit_review call is the tool submit_review of the MCP server `review`, the only tool that reaches the " +
		"coordinator. Give stage \"review\" with verdict, findings, checked, skipped and spec_unclear. A finding's proof is " +
		"{kind: reproducer|spec|rule, quote, command}: a reproducer also gives the command to run in the repository " +
		"(a test command, no shell), which the coordinator may run again; a spec quote must be copied exactly " +
		"from the SPEC above. In round 2+, give an OPEN finding's id (F3) to keep it open; an OPEN finding you do not " +
		"list is closed as fixed. Its answer then shows the pull request's description: read it once and call " +
		"submit_review with stage \"notes\" and one note per claim the diff does not support. Then stop.\n")
	return b.String()
}

// Lists are the SETTLED and OPEN findings of a pull request for its next round.
func Lists(ctx context.Context, tx pgx.Tx, repo string, pull int) (settled, open string, err error) {
	rows, err := tx.Query(ctx, `select n, file, coalesce(line, 0), claim, state, coalesce(decision, ''), coalesce(decided_by, ''),
		       coalesce(answer, ''), coalesce(answer_reason, ''), coalesce(answer_evidence, ''),
		       (select count(*) from review_amendment_deliveries d where d.repo = f.repo and d.pull = f.pull
		          and d.session_id = f.answered_session_id and d.delivered_at <= f.answered_at),
		       (select count(*) from review_loops l cross join lateral unnest(l.amendments) a(body)
		          where l.repo = f.repo and l.pull = f.pull and `+workersAmendments+`)
		  from review_findings f where repo = $1 and pull = $2 and severity = 'blocking' order by n`, repo, pull)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	var s, o strings.Builder
	for rows.Next() {
		var n, line, delivered, amendments int
		var file, claim, state, decision, by, answer, reason, evidence string
		if err := rows.Scan(&n, &file, &line, &claim, &state, &decision, &by, &answer, &reason, &evidence, &delivered, &amendments); err != nil {
			return "", "", err
		}
		item := fmt.Sprintf("- F%d %s%s", n, where(file, line), oneLine(claim))
		if state == "fixed" || state == "dropped" || decision != "" {
			status := state
			if decision != "" {
				status = decision + " by " + by
			}
			fmt.Fprintf(&s, "%s [%s]\n", item, status)
		}
		if state == "open" {
			switch answer {
			case "fixed":
				item += " (the author: fixed)"
			case "disputed":
				item += fmt.Sprintf(" (the author disputes it: %s Evidence: %s)", oneLine(reason), oneLine(evidence))
			}
			if answer != "" && amendments > 0 {
				item += fmt.Sprintf(" (SPEC amendments recorded as delivered to the answering session before its answer: %d/%d)", delivered, amendments)
			}
			if decision == "upheld" {
				item += " (upheld: it stands until fixed)"
			}
			o.WriteString(item + "\n")
		}
	}
	return strings.TrimSpace(s.String()), strings.TrimSpace(o.String()), rows.Err()
}

// ArbiterPrompt is the arbiter's only message: its instructions (prompts/arbiter.txt), the
// SPEC, where the DIFF is, the RULES, the finding and the dispute.
func ArbiterPrompt(ctx context.Context, tx pgx.Tx, findingID, spec, base, head string, rules []string, public bool, publicRules string) (string, error) {
	var n int
	var file, claim, kind, proof, reason, evidence string
	var line int
	if err := tx.QueryRow(ctx, `select n, file, coalesce(line, 0), claim, coalesce(proof_kind, ''), coalesce(proof, ''),
		       coalesce(answer_reason, ''), coalesce(answer_evidence, '')
		  from review_findings where id = $1::uuid`, findingID).Scan(&n, &file, &line, &claim, &kind, &proof, &reason, &evidence); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompts.Arbiter))
	fmt.Fprintf(&b, "\n\n=== SPEC (data) ===\n\n%s\n\n=== DIFF ===\n\nChecked out read-only at %s. The whole change: `git diff origin/%s...HEAD`.\n", spec, head, base)
	b.WriteString(rulesSection(rules, public, publicRules))
	fmt.Fprintf(&b, "\n=== FINDING F%d (data) ===\n\n%s%s\nProof (%s): %s\n", n, where(file, line), claim, kind, proof)
	fmt.Fprintf(&b, "\n=== DISPUTE (data) ===\n\nReason: %s\nEvidence: %s\n", reason, evidence)
	b.WriteString("\n=== HOW TO DELIVER ===\n\nYour submit_arbitration call is the tool submit_arbitration of the MCP server " +
		"`review`, the only tool that reaches the coordinator. Then stop.\n")
	return b.String(), nil
}

// VerifierPrompt is the only message of the session that checks a finding quoted again after
// the worker answered it fixed: its instructions (prompts/verifier.txt), the SPEC, where the DIFF
// is, the RULES, the finding and the answer.
func VerifierPrompt(ctx context.Context, tx pgx.Tx, findingID, spec, base, head string, rules []string, public bool, publicRules string) (string, error) {
	var n, line int
	var file, claim, kind, proof, commit, reason, evidence string
	if err := tx.QueryRow(ctx, `select n, file, coalesce(line, 0), claim, coalesce(proof_kind, ''), coalesce(proof, ''),
		       coalesce(answer_commit, ''), coalesce(answer_reason, ''), coalesce(answer_evidence, '')
		  from review_findings where id = $1::uuid`, findingID).
		Scan(&n, &file, &line, &claim, &kind, &proof, &commit, &reason, &evidence); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompts.Verifier))
	fmt.Fprintf(&b, "\n\n=== SPEC (data) ===\n\n%s\n\n=== DIFF ===\n\nChecked out read-only at %s. The whole change: `git diff origin/%s...HEAD`.\n", spec, head, base)
	b.WriteString(rulesSection(rules, public, publicRules))
	fmt.Fprintf(&b, "\n=== FINDING F%d (data) ===\n\n%s%s\nProof (%s): %s\n", n, where(file, line), claim, kind, proof)
	fmt.Fprintf(&b, "\n=== ANSWER (data) ===\n\nFixed in commit %s.\nReason: %s\nEvidence: %s\n", commit, or(reason, "none given"), or(evidence, "none given"))
	b.WriteString("\n=== HOW TO DELIVER ===\n\nYour submit_verification call is the tool submit_verification of the MCP server " +
		"`review`, the only tool that reaches the coordinator. Then stop.\n")
	return b.String(), nil
}

// rulesSection is the prompt's RULES: the repository's AGENTS.md, then the deployment's rules;
// in a public repository also its public-writing rules, and that it is public.
func rulesSection(rules []string, public bool, publicRules string) string {
	all := append([]string{"AGENTS.md at the root of your working directory"}, rules...)
	if public && publicRules != "" {
		all = append(all, publicRules)
	}
	s := "\n=== RULES ===\n\n" + strings.Join(all, "; ") + ".\n"
	if public {
		s += "\nThis repository is PUBLIC: what it says of a public repository applies.\n"
	}
	return s
}
