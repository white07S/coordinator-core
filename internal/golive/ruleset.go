// Package golive is the go-live kit: the checks that must all pass before the
// dispatcher starts sessions, the worker-token trial, and the switch. GitHub is reached through
// `gh` (the owner's login, or the worker's token in GH_TOKEN for that one command), so no token
// passes through this program's arguments or output. The rulesets and the worker's access are
// managed outside the coordinator: the kit only checks them.
package golive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// GH runs gh; env adds to the environment (a worker's token for that one command).
type GH func(ctx context.Context, env []string, args ...string) ([]byte, error)

// RunGH is GH through the real gh.
func RunGH(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, fmt.Errorf("gh %s: %s", strings.Join(args[:min(2, len(args))], " "), strings.TrimSpace(firstLine(string(ee.Stderr)+string(out))))
		}
		return out, err
	}
	return out, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ErrNeedsPro: rulesets on private repositories need GitHub Pro (or the repository public).
var ErrNeedsPro = errors.New("rulesets on this private repository need GitHub Pro: the owner upgrades the account")

// Protected is what the kit requires of each repository the coordinator writes, whoever wrote
// the rulesets (managed outside the coordinator): for each ref pattern, an active branch ruleset that
// requires a pull request, allows merge commits only, refuses force pushes and restricts updates
// (`update`: on a personal account's repository a Write collaborator could otherwise merge a pull
// request that needs no approval), excludes nothing, and lets nobody but the repository's admins
// (role 5) bypass it, so the worker, with Write, cannot merge.
var Protected = []string{"~DEFAULT_BRANCH", "refs/heads/coordinator-trial-base-*"}

type ruleset struct {
	Name        string `json:"name"`
	Target      string `json:"target"`
	Enforcement string `json:"enforcement"`
	// Absent (nil) when the caller may not edit the ruleset: then who bypasses is unknown.
	BypassActors *[]struct {
		ActorID   *int64 `json:"actor_id"`
		ActorType string `json:"actor_type"`
	} `json:"bypass_actors"`
	Conditions struct {
		RefName struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"ref_name"`
	} `json:"conditions"`
	Rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			AllowedMergeMethods []string `json:"allowed_merge_methods"`
		} `json:"parameters"`
	} `json:"rules"`
}

// problems says what this ruleset lacks to protect refs the kit's way; nothing when it does.
func (r ruleset) problems() []string {
	var p []string
	if r.Target != "branch" || r.Enforcement != "active" {
		p = append(p, fmt.Sprintf("target %q, enforcement %q", r.Target, r.Enforcement))
	}
	if len(r.Conditions.RefName.Exclude) > 0 {
		p = append(p, fmt.Sprintf("excludes %v", r.Conditions.RefName.Exclude))
	}
	var pr, nonFF, update bool
	for _, rule := range r.Rules {
		switch rule.Type {
		case "pull_request":
			pr = slices.Equal(rule.Parameters.AllowedMergeMethods, []string{"merge"})
		case "non_fast_forward":
			nonFF = true
		case "update":
			update = true
		}
	}
	if !pr {
		p = append(p, "no pull request rule allowing merge commits only")
	}
	if !nonFF {
		p = append(p, "force pushes allowed")
	}
	if !update {
		p = append(p, "updates not restricted (a Write collaborator could merge)")
	}
	if r.BypassActors == nil {
		return append(p, "who may bypass is not shown (the check needs the owner's gh login)")
	}
	for _, a := range *r.BypassActors {
		if a.ActorType != "RepositoryRole" || a.ActorID == nil || *a.ActorID != 5 {
			p = append(p, fmt.Sprintf("bypass by %s %v, not only Admin", a.ActorType, a.ActorID))
		}
	}
	return p
}

// CheckProtection says, for each pattern of Protected, what keeps the repository from being
// protected; an empty map when it is.
func CheckProtection(ctx context.Context, gh GH, repo string) (map[string]string, error) {
	// One id per line: gh's --paginate joins pages as separate JSON documents.
	out, err := gh(ctx, nil, "api", "repos/"+repo+"/rulesets", "--paginate", "--jq", ".[].id")
	if err != nil {
		if strings.Contains(err.Error(), "Upgrade to GitHub Pro") {
			return nil, ErrNeedsPro
		}
		return nil, err
	}
	var list []struct{ ID int64 }
	for _, f := range strings.Fields(string(out)) {
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("rulesets of %s: %q is no id", repo, f)
		}
		list = append(list, struct{ ID int64 }{id})
	}
	why := map[string]string{}
	for _, ref := range Protected {
		why[ref] = "no ruleset"
	}
	for _, r := range list {
		out, err := gh(ctx, nil, "api", fmt.Sprintf("repos/%s/rulesets/%d", repo, r.ID))
		if err != nil {
			return nil, err
		}
		var rs ruleset
		if err := json.Unmarshal(out, &rs); err != nil {
			return nil, err
		}
		for _, ref := range Protected {
			if why[ref] == "" || !slices.Contains(rs.Conditions.RefName.Include, ref) {
				continue
			}
			if p := rs.problems(); len(p) > 0 {
				why[ref] = fmt.Sprintf("%q: %s", rs.Name, strings.Join(p, "; "))
			} else {
				why[ref] = ""
			}
		}
	}
	for ref, w := range why {
		if w == "" {
			delete(why, ref)
		}
	}
	return why, nil
}
