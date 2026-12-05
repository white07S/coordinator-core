// Package refactor is the weekly refactor sweep: over a repository's main, it finds what
// parallel agents left behind (near-duplicate code worth merging, functions grown too large) and
// files each finding as one small, behaviour-preserving issue through intake.
package refactor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/white07S/coordinator-core/internal/dupl"
)

// Place is a function a finding is about.
type Place struct {
	File       string
	Func       string // the enclosing function or method ("" outside any)
	Start, End int
}

func (p Place) String() string {
	if p.Func == "" {
		return fmt.Sprintf("%s:%d-%d", p.File, p.Start, p.End)
	}
	return fmt.Sprintf("%s:%d-%d (%s)", p.File, p.Start, p.End, p.Func)
}

// Finding is one thing to refactor: near-duplicates to merge (Kind duplicate, two places or
// more) or one function too long to change safely (Kind long).
type Finding struct {
	Kind   string // duplicate, long
	Places []Place
}

// Fingerprint names the finding by its files and functions, not its lines (which move as code
// changes around it): the same finding next week is the same fingerprint.
func (f Finding) Fingerprint() string {
	var parts []string
	for _, p := range f.Places {
		if p.Func == "" { // outside any one function: its place is all there is
			parts = append(parts, fmt.Sprintf("%s@%d", p.File, p.Start))
			continue
		}
		parts = append(parts, p.File+"#"+p.Func)
	}
	slices.Sort(parts)
	sum := sha256.Sum256([]byte(f.Kind + "|" + strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:8])
}

// Options are the sweep's thresholds.
type Options struct {
	MaxLines  int // a function longer than this is a finding; 0: 80
	Threshold int // dupl's smallest clone, in syntax tree tokens; 0: 100
	// SameThing is the length (lines) from which two copies alone are a finding: below it, the
	// rule of three (a wrong abstraction is worse than a little duplication). 0: 30.
	SameThing int
}

func (o Options) maxLines() int  { return or(o.MaxLines, 80) }
func (o Options) threshold() int { return or(o.Threshold, 100) }
func (o Options) sameThing() int { return or(o.SameThing, 30) }

func or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Find returns the findings of the Go code in dir (tests, vendored and generated files left
// out), given dupl's plumbing output for it: duplicates first, then long functions, the longest
// first.
func Find(dir string, plumbing []byte, o Options) ([]Finding, error) {
	funcs, err := functions(dir)
	if err != nil {
		return nil, err
	}
	var out []Finding
	for _, group := range groups(dupl.Parse(plumbing), func(file string) bool { _, ok := funcs[file]; return ok }) {
		if len(group) < 3 && !(len(group) == 2 && lines(group[0]) >= o.sameThing() && lines(group[1]) >= o.sameThing()) {
			continue // the rule of three
		}
		f := Finding{Kind: "duplicate"}
		for _, s := range group {
			f.Places = append(f.Places, Place{File: s.File, Func: enclosing(funcs[s.File], s), Start: s.Start, End: s.End})
		}
		out = append(out, f)
	}
	var long []Finding
	for _, fs := range funcs {
		for _, fn := range fs {
			if fn.End-fn.Start+1 > o.maxLines() {
				long = append(long, Finding{Kind: "long", Places: []Place{fn}})
			}
		}
	}
	// The longest first (the weekly cap takes the worst), then by place.
	slices.SortFunc(long, func(a, b Finding) int {
		la, lb := a.Places[0].End-a.Places[0].Start, b.Places[0].End-b.Places[0].Start
		if la != lb {
			return lb - la
		}
		if c := strings.Compare(a.Places[0].File, b.Places[0].File); c != 0 {
			return c
		}
		return a.Places[0].Start - b.Places[0].Start
	})
	out = append(out, long...)
	// Overlapping clones of the same functions are one finding.
	seen := map[string]bool{}
	var unique []Finding
	for _, f := range out {
		if fp := f.Fingerprint(); !seen[fp] {
			seen[fp] = true
			unique = append(unique, f)
		}
	}
	return unique, nil
}

func lines(s dupl.Span) int { return s.End - s.Start + 1 }

// groups joins dupl's pairs (a ring of copies) into groups, then keeps the copies in files the
// sweep reads (keep: no tests, vendored, generated or hidden code; joined first, so a copy left
// out does not break the ring), each sorted by file and line, the groups by their first copy.
func groups(cs []dupl.Clone, keep func(file string) bool) [][]dupl.Span {
	parent := map[dupl.Span]dupl.Span{}
	var find func(s dupl.Span) dupl.Span
	find = func(s dupl.Span) dupl.Span {
		p, ok := parent[s]
		if !ok || p == s {
			parent[s] = s
			return s
		}
		r := find(p)
		parent[s] = r
		return r
	}
	for _, c := range cs {
		parent[find(c.Span)] = find(c.Of)
	}
	byRoot := map[dupl.Span][]dupl.Span{}
	for s := range parent {
		if !keep(s.File) {
			continue
		}
		r := find(s)
		byRoot[r] = append(byRoot[r], s)
	}
	var out [][]dupl.Span
	for _, g := range byRoot {
		slices.SortFunc(g, cmpSpan)
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b []dupl.Span) int { return cmpSpan(a[0], b[0]) })
	return out
}

func cmpSpan(a, b dupl.Span) int {
	if c := strings.Compare(a.File, b.File); c != 0 {
		return c
	}
	return a.Start - b.Start
}

// skip leaves out tests (repetition is their norm), vendored code and testdata.
func skip(file string) bool {
	return strings.HasSuffix(file, "_test.go") || strings.Contains("/"+file, "/vendor/") || strings.Contains("/"+file, "/testdata/")
}

// functions is every function and method of the Go files under dir, by file (relative to dir).
func functions(dir string) (map[string][]Place, error) {
	out := map[string][]Place{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor" || d.Name() == "testdata" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || skip(rel) {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return nil // not Go this sweep can read: left alone
		}
		if ast.IsGenerated(f) {
			return nil
		}
		if _, ok := out[rel]; !ok {
			out[rel] = nil // read: its copies count, functions or not
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				name = recv(fn.Recv.List[0].Type) + "." + name
			}
			out[rel] = append(out[rel], Place{File: rel, Func: name,
				Start: fset.Position(fn.Pos()).Line, End: fset.Position(fn.End()).Line})
		}
		return nil
	})
	return out, err
}

func recv(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return recv(t.X)
	case *ast.IndexExpr:
		return recv(t.X)
	case *ast.IndexListExpr:
		return recv(t.X)
	case *ast.Ident:
		return t.Name
	}
	return "?"
}

// enclosing is the function a span lies in ("" if none).
func enclosing(funcs []Place, s dupl.Span) string {
	for _, f := range funcs {
		if s.Start >= f.Start && s.End <= f.End {
			return f.Func
		}
	}
	return ""
}
