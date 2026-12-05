package claims

import (
	"slices"
	"testing"
)

// The form's Touches section: one path per line or comma, list marks and backticks
// dropped; none is the whole repository. Only the last heading counts.
func TestTouches(t *testing.T) {
	for _, c := range []struct {
		body string
		want []string
	}{
		{"### Goal\n\nx\n\n### Touches\n\n`internal/store/migrations`, web/\n- drills\n\n### Type\n\nchore\n",
			[]string{"internal/store/migrations", "web", "drills"}},
		{"### Touches\n\n_No response_\n\n### Type\n\nchore", nil},
		{"### Goal\n\nno section", nil},
		{"### Touches\n\nquoted/example\n\n### Touches\n\n./site/web/\n", []string{"site/web"}},
		// As intake writes it: the coordinator's marker follows the last section.
		{"### Layer\n\nsite\n\n### Touches\n\n_No response_\n\n<!-- coordinator:intake:45a47cdf:create -->", nil},
		{"### Touches\n\ncore/a\n\n<!-- coordinator:intake:45a47cdf:create -->", []string{"core/a"}},
		// Words for nothing or everything, a leading slash, paths on one line.
		{"### Touches\n\nnone\n", nil},
		{"### Touches\n\nN/A\n", nil},
		{"### Touches\n\ncore/a\nall\n", nil},
		{"### Touches\n\n/internal/store site/web\n", []string{"internal/store", "site/web"}},
	} {
		if got := Touches(c.body); !slices.Equal(got, c.want) {
			t.Errorf("%q: %q, want %q", c.body, got, c.want)
		}
	}
}

// Overlap by whole path segments; none overlaps anything.
func TestOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b []string
		want bool
	}{
		{[]string{"internal/store"}, []string{"internal/store/migrations"}, true},
		{[]string{"internal/store/migrations"}, []string{"internal/store/migrations"}, true},
		{[]string{"internal/stor"}, []string{"internal/store"}, false},
		{[]string{"internal/store/migrations"}, []string{"internal/store/fx", "site"}, false},
		{nil, []string{"site"}, true},
		{[]string{"site"}, nil, true},
	} {
		if got := Overlap(c.a, c.b); got != c.want {
			t.Errorf("%q %q: %v", c.a, c.b, got)
		}
	}
}
