package refactor

import (
	"context"
	"crypto/rand"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// Each finding is filed once: a second run files nothing new; at most perWeek in seven days.
func TestFileOnceAndCapped(t *testing.T) {
	s := storetest.Open(t)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	repo := fmt.Sprintf("t/sweep-%x", b)
	t.Cleanup(func() {
		_ = s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `delete from refactor_findings where repo = $1`, repo)
			return err
		})
	})
	var findings []Finding
	for i := range 5 {
		findings = append(findings, Finding{Kind: "long", Places: []Place{{File: "x.go", Func: fmt.Sprintf("F%d", i), Start: 1, End: 200}}})
	}
	in := &fakeIntake{}
	ctx := context.Background()
	filed, err := File(ctx, s, in, "claude", repo, findings[:2], 3)
	if err != nil || len(filed) != 2 {
		t.Fatalf("first run: %v %v", filed, err)
	}
	filed, err = File(ctx, s, in, "claude", repo, findings[:2], 3)
	if err != nil || len(filed) != 0 || len(in.tasks) != 2 {
		t.Fatalf("second run filed again: %v %v (%d submitted)", filed, err, len(in.tasks))
	}
	// A refusal is not recorded and does not count: the next finding is filed instead.
	in.refuse = map[string]bool{Task(repo, findings[2]).Title: true}
	filed, err = File(ctx, s, in, "claude", repo, findings, 3)
	if err != nil || len(filed) != 1 || filed[0] != Task(repo, findings[3]).Title || len(in.tasks) != 4 {
		t.Fatalf("past the weekly cap, or a refusal counted: %v %v (%d submitted)", filed, err, len(in.tasks))
	}
}
