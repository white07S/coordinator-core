package intake

import (
	"strings"
	"testing"
)

// Layer (open core) is optional; when given it is one of the form's options and goes into the
// issue body under its own heading.
func TestLayer(t *testing.T) {
	task := Task{RequestID: "00000000-0000-0000-0000-000000000001", Repository: "o/r", Title: "t", Goal: "g", Context: "c",
		DoneWhen: "- [ ] x", NotInScope: "n", BlockedBy: "none", Type: "feature", Size: "S", Who: "agents may take it"}
	task.normalize()
	if why := task.validate(); why != "" {
		t.Fatalf("no layer: %s", why)
	}
	if !strings.Contains(task.body(), "### Layer\n\n_No response_") {
		t.Fatalf("%s", task.body())
	}
	task.Layer = "not sure"
	if why := task.validate(); why != "" || !strings.Contains(task.body(), "### Layer\n\nnot sure") {
		t.Fatalf("%s\n%s", why, task.body())
	}
	task.Layer = "public"
	if why := task.validate(); why != "invalid Layer: public" {
		t.Fatalf("%q", why)
	}
}

// Touches is optional and goes into the body under its own heading, the last one.
func TestTouchesSection(t *testing.T) {
	task := Task{RequestID: "00000000-0000-0000-0000-000000000001", Repository: "o/r", Title: "t", Goal: "g", Context: "c",
		DoneWhen: "- [ ] x", NotInScope: "n", BlockedBy: "none", Type: "feature", Size: "S", Who: "agents may take it",
		Touches: "internal/outbox\nweb/src/"}
	task.normalize()
	if why := task.validate(); why != "" ||
		!strings.HasSuffix(task.body(), "### Touches\n\ninternal/outbox\nweb/src/") {
		t.Fatalf("%s\n%s", why, task.body())
	}
	task.Touches = ""
	if !strings.Contains(task.body(), "### Touches\n\n_No response_") {
		t.Fatalf("%s", task.body())
	}
}

// ready: the owner's approval, the only way to Todo; checked for who, how and where.
func TestReadyField(t *testing.T) {
	task := Task{RequestID: "00000000-0000-0000-0000-000000000001", Repository: "o/r", Title: "t", Goal: "g", Context: "c",
		DoneWhen: "- [ ] x", NotInScope: "n", BlockedBy: "none", Type: "feature", Size: "S", Who: "agents may take it"}
	task.normalize()
	ok := &Ready{By: "owner", Via: "lead", Ref: "https://github.com/o/r/issues/1#issuecomment-2"}
	for _, c := range []struct {
		status string
		ready  *Ready
		want   string
	}{
		{"", nil, ""},
		{"Backlog", nil, ""},
		{"Todo", nil, "status Todo needs ready"},
		{"", ok, ""},
		{"Todo", ok, ""},
		{"Backlog", ok, "ready means Todo"},
		{"", &Ready{By: "lead", Via: "lead", Ref: ok.Ref}, "by must be owner"},
		{"", &Ready{By: "owner", Via: "worker", Ref: ok.Ref}, "via must be"},
		{"", &Ready{By: "owner", Via: "lead", Ref: "trust me"}, "ref must be one link"},
		{"", &Ready{By: "owner", Via: "lead", Ref: "https://github.com/o/r @someone"}, "ref must be one link"},
	} {
		task.Status, task.Ready = c.status, c.ready
		if got := task.validate(); (c.want == "" && got != "") || !strings.Contains(got, c.want) {
			t.Errorf("%q %+v: %q, want %q", c.status, c.ready, got, c.want)
		}
	}
}
