package outbox

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// No scopes (production) keeps every row; scopes keep the rows under one of their prefixes.
func TestScopeFilter(t *testing.T) {
	s := storetest.Open(t)
	keys := []string{"a/x#1", "a/y#2", "intake:42", "b/z#3"}
	for _, c := range []struct {
		scopes []string
		want   []string
	}{
		{nil, keys},
		{[]string{}, keys},
		{[]string{"a/x"}, []string{"a/x#1"}},
		{[]string{"intake:42", "b/"}, []string{"intake:42", "b/z#3"}},
	} {
		var got []string
		err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `select o.order_key from unnest($2::text[]) with ordinality o(order_key, i)
				where `+scopeFilter+` order by i`, c.scopes, keys)
			if err != nil {
				return err
			}
			got, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("scopes %v: %v, want %v", c.scopes, got, c.want)
		}
	}
}
