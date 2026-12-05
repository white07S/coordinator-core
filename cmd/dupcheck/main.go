// Command dupcheck reports near-duplicate Go code that a change adds or touches: it runs
// dupl over the tree and keeps the findings with a side in a file changed since -base. It is a
// warning, never a failure: findings exit 0 (as GitHub annotations under Actions), and only its
// own errors (git or dupl not running) exit 1, which CI also lets pass.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"github.com/white07S/coordinator-core/internal/dupl"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func main() {
	base := flag.String("base", "origin/main", "report duplicates touching files changed since this ref")
	threshold := flag.Int("t", 100, "dupl's threshold: the smallest clone, in syntax tree tokens")
	flag.Parse()
	log.SetFlags(0)

	annotate := os.Getenv("GITHUB_ACTIONS") == "true"
	fail := func(err error) { // shown on the PR too, since CI lets the step pass
		if annotate {
			fmt.Printf("::warning title=dupcheck did not run::%s\n", strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(err.Error()))
		}
		log.Fatalf("dupcheck: %v", err)
	}
	// --no-renames: a moved and edited file is new here (git would call it R, not A or M).
	changed, err := run("git", "diff", "--name-only", "--no-renames", "--diff-filter=AM", *base+"...HEAD", "--", "*.go")
	if err != nil {
		fail(err)
	}
	out, err := run("go", "run", dupl.Tool, "-plumbing", "-t", strconv.Itoa(*threshold), ".")
	if err != nil {
		fail(err)
	}
	Print(os.Stdout, Touching(dupl.Parse(out), strings.Fields(string(changed))), annotate)
}

func run(name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Touching keeps the clones whose own side is in a changed file, leaving out tests (where
// repetition is the norm). dupl reports each pair both ways, so a pair with one changed side is
// reported once, on that side; with both sides changed, on each.
func Touching(cs []dupl.Clone, changed []string) []dupl.Clone {
	in := map[string]bool{}
	for _, f := range changed {
		in[f] = true
	}
	var keep []dupl.Clone
	for _, c := range cs {
		if in[c.Span.File] && !strings.HasSuffix(c.Span.File, "_test.go") && !strings.HasSuffix(c.Of.File, "_test.go") {
			keep = append(keep, c)
		}
	}
	return keep
}

// Print writes the clones, as GitHub warning annotations when annotate is set.
func Print(w io.Writer, cs []dupl.Clone, annotate bool) {
	for _, c := range cs {
		msg := fmt.Sprintf("near-duplicate of %s: reuse or extract it, or say in the PR why not", c.Of)
		if annotate {
			fmt.Fprintf(w, "::warning file=%s,line=%d,endLine=%d,title=duplicate::%s\n", c.Span.File, c.Span.Start, c.Span.End, msg)
		} else {
			fmt.Fprintf(w, "%s: %s\n", c.Span, msg)
		}
	}
	if len(cs) == 0 && !annotate {
		fmt.Fprintln(w, "dupcheck: no near-duplicates in the changed files")
	}
}
