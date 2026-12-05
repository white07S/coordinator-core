package main

import (
	"bytes"
	"testing"

	"github.com/white07S/coordinator-core/internal/dupl"
)

const plumbing = `internal/a/a.go:10-30: duplicate of internal/b/b.go:5-25
internal/b/b.go:5-25: duplicate of internal/a/a.go:10-30
internal/a/a_test.go:1-9: duplicate of internal/c/c_test.go:3-11
internal/c/c_test.go:3-11: duplicate of internal/a/a_test.go:1-9
found 2 clone groups
`

// Only the changed file's side is reported, once; tests are left out; other lines are ignored.
func TestTouching(t *testing.T) {
	cs := dupl.Parse([]byte(plumbing))
	if len(cs) != 4 {
		t.Fatalf("parsed %+v", cs)
	}
	got := Touching(cs, []string{"internal/a/a.go", "internal/a/a_test.go"})
	if len(got) != 1 || got[0].Span.String() != "internal/a/a.go:10-30" || got[0].Of.String() != "internal/b/b.go:5-25" {
		t.Fatalf("%+v", got)
	}
	var b bytes.Buffer
	Print(&b, got, true)
	want := "::warning file=internal/a/a.go,line=10,endLine=30,title=duplicate::near-duplicate of internal/b/b.go:5-25: reuse or extract it, or say in the PR why not\n"
	if b.String() != want {
		t.Fatalf("%q", b.String())
	}
	if got := Touching(cs, []string{"internal/z.go"}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}
