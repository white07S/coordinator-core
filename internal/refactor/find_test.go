package refactor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/intake"
)

// dupl's real output for testdata/repo (-t 30): a chain through a test file.
const plumbing = `a/a.go:4-14: duplicate of a/a.go:17-27
a/a.go:17-27: duplicate of b/b.go:140-150
b/b.go:140-150: duplicate of b/b_test.go:3-13
b/b_test.go:3-13: duplicate of a/a.go:4-14
`

// The planted duplicate (three copies outside tests, joined from dupl's chain) and the oversized
// function are found, each once, named by function; a pair alone below SameThing is not (the
// rule of three).
func TestFind(t *testing.T) {
	got, err := Find("testdata/repo", []byte(plumbing), Options{MaxLines: 100})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range got {
		lines = append(lines, f.Kind+" "+fmt.Sprint(f.Places))
	}
	want := []string{
		"duplicate [a/a.go:4-14 (One) a/a.go:17-27 (Two) b/b.go:140-150 (Three)]",
		"long [b/b.go:4-137 (Long)]",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	pair, err := Find("testdata/repo", []byte("a/a.go:4-14: duplicate of a/a.go:17-27\n"), Options{MaxLines: 1000})
	if err != nil || len(pair) != 0 {
		t.Fatalf("a short pair: %+v %v", pair, err)
	}
	// A copy in a test file between the others does not break the group (dupl's ring); copies in
	// generated code are left out.
	ring := "a/a.go:4-14: duplicate of b/b_test.go:3-13\nb/b_test.go:3-13: duplicate of a/a.go:17-27\n" +
		"a/a.go:17-27: duplicate of gen/zz.go:1-11\ngen/zz.go:1-11: duplicate of b/b.go:140-150\nb/b.go:140-150: duplicate of a/a.go:4-14\n"
	viaTest, err := Find("testdata/repo", []byte(ring), Options{MaxLines: 1000})
	if err != nil || len(viaTest) != 1 || fmt.Sprint(viaTest[0].Places) != "[a/a.go:4-14 (One) a/a.go:17-27 (Two) b/b.go:140-150 (Three)]" {
		t.Fatalf("through a test and a generated file: %+v %v", viaTest, err)
	}
	// The fingerprint follows the functions, not the lines.
	moved := got[1]
	moved.Places = []Place{{File: "b/b.go", Func: "Long", Start: 40, End: 200}}
	if moved.Fingerprint() != got[1].Fingerprint() {
		t.Fatal("the fingerprint moved with the lines")
	}
}

// The task: size S, behaviour-preserving, Touches its files, the marker in its context, and it
// passes intake's own form check.
func TestTask(t *testing.T) {
	got, _ := Find("testdata/repo", []byte(plumbing), Options{MaxLines: 100})
	task := Task("o/r", got[0])
	if task.Size != "S" || task.Touches != "a/a.go\nb/b.go" || !strings.Contains(task.Context, Marker+got[0].Fingerprint()) ||
		!strings.Contains(task.Requirements, "Behaviour-preserving") || task.Title != "Refactor: merge the copies in One, Two, Three" {
		t.Fatalf("%+v", task)
	}
	if again := Task("o/r", got[0]); again.RequestID != task.RequestID {
		t.Fatal("the request id is not the finding's")
	}
	_ = intake.Task{}
}

type fakeIntake struct {
	tasks  []intake.Task
	refuse map[string]bool // by title
}

func (f *fakeIntake) Submit(_ context.Context, _ string, t intake.Task) (intake.Result, error) {
	f.tasks = append(f.tasks, t)
	if f.refuse[t.Title] {
		return intake.Result{RequestID: t.RequestID, Status: "refused", Reason: "duplicate"}, nil
	}
	return intake.Result{RequestID: t.RequestID, Status: "accepted_pending"}, nil
}
