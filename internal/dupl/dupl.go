// Package dupl reads the near-duplicate detector's findings: the pull request check
// (cmd/dupcheck) and the weekly refactor sweep (internal/refactor) share it.
package dupl

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Tool is the detector, pinned; run with `go run`, so it is no dependency of the module.
const Tool = "github.com/mibk/dupl@v1.0.0"

// Span is a range of lines in a file.
type Span struct {
	File       string
	Start, End int
}

func (s Span) String() string { return fmt.Sprintf("%s:%d-%d", s.File, s.Start, s.End) }

// Clone is one finding of dupl: Span duplicates Of.
type Clone struct{ Span, Of Span }

var line = regexp.MustCompile(`^(.+):(\d+)-(\d+): duplicate of (.+):(\d+)-(\d+)$`)

// Parse reads dupl's -plumbing output. Lines it does not recognise are left out.
func Parse(out []byte) []Clone {
	var cs []Clone
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		m := line.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		n := func(s string) int { v, _ := strconv.Atoi(s); return v }
		cs = append(cs, Clone{Span{m[1], n(m[2]), n(m[3])}, Span{m[4], n(m[5]), n(m[6])}})
	}
	return cs
}

// Run runs the detector over the Go code in dir, paths relative to it, and gives its plumbing
// output (threshold: the smallest clone in syntax tree tokens; 0: 100).
func Run(ctx context.Context, dir string, threshold int) ([]byte, error) {
	if threshold <= 0 {
		threshold = 100
	}
	cmd := exec.CommandContext(ctx, "go", "run", Tool, "-plumbing", "-t", strconv.Itoa(threshold), ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("dupl in %s: %w", dir, err)
	}
	return out, nil
}
