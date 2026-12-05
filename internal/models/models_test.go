package models

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store/storetest"
)

var policy = Policy{
	{Provider: "claude", Type: "chore", Size: "S", Model: "haiku"},
	{Provider: "claude", Size: "L", Model: "opus", Effort: "max"},
	{Provider: "claude", Model: "sonnet", Effort: "low"},
	{Provider: "codex", Type: "bug", Model: "gpt-6-astra", Effort: "xhigh"},
	{Provider: "codex", Model: "default"},
}

func TestChoose(t *testing.T) {
	for _, c := range []struct {
		provider, typ, size, issue string
		want                       Choice
	}{
		{"claude", "chore", "S", "", Choice{Model: "haiku", From: "policy"}},
		{"claude", "feature", "L", "", Choice{Model: "opus", Effort: "max", From: "policy"}},
		{"claude", "bug", "M", "", Choice{Model: "sonnet", Effort: "low", From: "policy"}},
		{"codex", "bug", "S", "", Choice{Model: "gpt-6-astra", Effort: "xhigh", From: "policy"}},
		{"codex", "feature", "M", "", Choice{From: "policy"}}, // "default": the tool's own
		{"claude", "chore", "S", "opus", Choice{Model: "opus", From: "issue"}},
		{"claude", "feature", "L", "sonnet", Choice{Model: "sonnet", Effort: "max", From: "issue"}}, // the rule's effort stays
		{"claude", "chore", "S", "claude-\u212Aelvin", Choice{Model: "haiku", From: "policy"}},      // not ASCII
		{"claude", "chore", "S", "claude-opus-5-5", Choice{Model: "claude-opus-5-5", From: "issue"}},
		{"claude", "chore", "S", "gpt-6-astra", Choice{Model: "haiku", From: "policy"}}, // another provider's
		{"codex", "chore", "S", "o9-mini", Choice{Model: "o9-mini", From: "issue"}},
		{"claude", "chore", "S", "opus; rm -rf ~", Choice{Model: "haiku", From: "policy"}}, // not a safe name
		{"claude", "chore", "S", "$(id)", Choice{Model: "haiku", From: "policy"}},
		{"claude", "chore", "S", "claude-x;touch /tmp/p", Choice{Model: "haiku", From: "policy"}}, // a known prefix, unsafe
		{"codex", "chore", "S", "gpt-6 --yolo", Choice{From: "policy"}},
	} {
		if got := policy.Choose(c.provider, c.typ, c.size, c.issue); got != c.want {
			t.Errorf("%+v: got %+v", c, got)
		}
	}
	if got := (Policy{}).Choose("claude", "bug", "S", ""); got != (Choice{From: "default"}) {
		t.Errorf("empty policy: %+v", got)
	}
}

func TestCheck(t *testing.T) {
	if err := policy.Check(); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Policy{
		"provider":    {{Provider: "gemini", Model: "default"}},
		"type":        {{Provider: "claude", Type: "epic", Model: "default"}},
		"size":        {{Provider: "claude", Size: "XL", Model: "default"}},
		"no model":    {{Provider: "claude"}},
		"wrong tool":  {{Provider: "claude", Model: "gpt-6-astra"}},
		"effort":      {{Provider: "claude", Model: "opus", Effort: "minimal"}},
		"unsafe name": {{Provider: "claude", Model: "claude-x;y"}},
	} {
		if p.Check() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestField(t *testing.T) {
	body := "### Context\n\nfor example:\n\n### Model\n\nopus\n\n### Type\n\nbug\n\n### Model\n\nclaude-sonnet-5-5\n"
	if m, ty := Field(body, "Model"), Field(body, "Type"); m != "claude-sonnet-5-5" || ty != "bug" {
		t.Fatalf("%q %q", m, ty)
	}
	if m := Field("### Model\n\n_No response_\n", "Model"); m != "" {
		t.Fatalf("%q", m)
	}
	if m := Field("### Size\n\nM\n", "Model"); m != "" {
		t.Fatalf("%q", m)
	}
	if ty := Field("### Type\n\n### Size\n\nM\n", "Type"); ty != "" {
		t.Fatalf("an empty section read the next heading: %q", ty)
	}
	if s := Field("### Size\r\n\r\nM\r\n", "Size"); s != "M" {
		t.Fatalf("%q", s)
	}
}

// The choice is stored on the session.
func TestRecord(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	name := storetest.Name(t)
	var id string
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `insert into agents (name, provider, token_hash) values ($1, 'claude', $2)`, name, []byte(name)); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state) values ($1, 'claude', 'dispatcher', 'starting')
			returning id::text`, name).Scan(&id); err != nil {
			return err
		}
		return Record(ctx, tx, id, Choice{Model: "opus", Effort: "high", From: "issue"})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `delete from sessions where agent = $1`, name)
			_, err := tx.Exec(ctx, `delete from agents where name = $1`, name)
			return err
		})
	})
	var model, effort, from string
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select model, effort, model_from from sessions where id = $1::uuid`, id).Scan(&model, &effort, &from)
	}); err != nil || model != "opus" || effort != "high" || from != "issue" {
		t.Fatalf("%q %q %q %v", model, effort, from, err)
	}
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return Record(ctx, tx, "00000000-0000-4000-8000-000000000000", Choice{From: "default"})
	}); err == nil || !strings.Contains(err.Error(), "no session") {
		t.Fatalf("a missing session: %v", err)
	}
}
