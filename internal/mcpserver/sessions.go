package mcpserver

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/store"
)

// Session is one running session as list_sessions shows it.
type Session struct {
	ID         string `json:"id"`
	Agent      string `json:"agent"`
	Provider   string `json:"provider"`
	Model      string `json:"model,omitempty"`
	Issue      string `json:"issue,omitempty" jsonschema:"owner/repo#n, when the session works on an issue"`
	State      string `json:"state"`
	StartedBy  string `json:"started_by" jsonschema:"dispatcher or owner"`
	RemoteName string `json:"remote_name,omitempty" jsonschema:"the name to find it under in the Claude or Codex app"`
	AgeSeconds int64  `json:"age_seconds"`
}

type listSessionsOut struct {
	Sessions []Session `json:"sessions"`
}

func addSessionTools(srv *mcp.Server, s *store.Store) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_sessions",
		Description: "List the sessions that are running now: agent, issue, model, state and age.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listSessionsOut, error) {
		out, err := listSessions(ctx, s)
		return nil, listSessionsOut{Sessions: out}, err
	})
}

// listSessions reads the open sessions; ages come from the database's clock (DESIGN §1).
func listSessions(ctx context.Context, s *store.Store) ([]Session, error) {
	out := []Session{}
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		out = out[:0]
		rows, err := tx.Query(ctx, `
			select id::text, agent, provider, coalesce(model, ''),
			       coalesce(repo || '#' || issue::text, ''), state, started_by, coalesce(remote_name, ''),
			       extract(epoch from now() - created_at)::bigint
			  from sessions where ended_at is null order by created_at`)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) {
			var x Session
			err := r.Scan(&x.ID, &x.Agent, &x.Provider, &x.Model, &x.Issue, &x.State, &x.StartedBy, &x.RemoteName, &x.AgeSeconds)
			return x, err
		})
		return err
	})
	if out == nil {
		out = []Session{} // an empty list, not null: the tool's output schema says array
	}
	return out, err
}
