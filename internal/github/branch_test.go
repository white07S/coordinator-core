package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github/fake"
)

func TestBranchHeadConditionalRead(t *testing.T) {
	f := fake.New()
	defer f.Close()
	f.AddRepo("o/r")
	c := New("test", Options{BaseURL: f.URL()})
	ctx := context.Background()
	if at, err := c.BranchHead(ctx, "o/r", "topic/work"); err != nil || !at.CommittedAt.IsZero() || at.SHA != "" {
		t.Fatalf("missing branch: %v, %v", at, err)
	}
	at := time.Date(2026, 11, 25, 1, 2, 3, 0, time.UTC)
	f.SetBranchCommit("o/r", "topic/work", at)
	for range 2 {
		if got, err := c.BranchHead(ctx, "o/r", "topic/work"); err != nil || !got.CommittedAt.Equal(at) || got.SHA != at.Format(time.RFC3339Nano) {
			t.Fatalf("date: %v, %v", got, err)
		}
	}
	if f.NotModified() != 1 {
		t.Fatalf("304s = %d", f.NotModified())
	}
	f.SetBranchCommit("o/r", "topic/work", at.Add(time.Hour))
	if got, err := c.BranchHead(ctx, "o/r", "topic/work"); err != nil || !got.CommittedAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("changed branch: %v, %v", got, err)
	}
}

func TestBranchHeadFailuresAreNotInactivity(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status) // Includes a malformed 200 without a date.
			}))
			defer server.Close()
			c := New("test", Options{BaseURL: server.URL})
			if _, err := c.BranchHead(context.Background(), "o/r", "branch"); err == nil {
				t.Fatal("failed read reported as no commit")
			}
		})
	}
}
