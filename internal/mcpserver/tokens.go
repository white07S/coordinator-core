package mcpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/store"
)

// A token is 32 random bytes, base64url. Only its SHA-256 is stored: the token itself is shown
// once, to whoever made it, and never kept.

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

var agentName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)

// ErrAgentDisabled and ErrOtherProvider are IssueToken's refusals for an existing agent.
var (
	ErrAgentDisabled = errors.New("the agent is disabled: re-enable it explicitly")
	ErrOtherProvider = errors.New("the agent exists with another provider")
)

// IssueToken makes a new token for agent and returns it: it creates the agent, or replaces an
// existing agent's token so the old one stops working. It refuses an existing agent of another
// provider, and a disabled agent unless enable is set.
func IssueToken(ctx context.Context, s *store.Store, agent, provider string, enable bool) (string, error) {
	if !agentName.MatchString(agent) {
		return "", fmt.Errorf("agent name %q: lower-case letters, digits and dashes", agent)
	}
	if agent == intake.SplitAgent { // the coordinator's own submissions: no MCP agent may pass for them
		return "", fmt.Errorf("agent name %q is the coordinator's own", agent)
	}
	switch provider {
	case "claude", "codex", "other":
	default:
		return "", fmt.Errorf("provider %q: claude, codex or other", provider)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var oldProvider string
		var disabled bool
		err := tx.QueryRow(ctx, `select provider, disabled_at is not null from agents where name = $1 for update`,
			agent).Scan(&oldProvider, &disabled)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, err = tx.Exec(ctx, `insert into agents (name, provider, token_hash) values ($1, $2, $3)`,
				agent, provider, hashToken(token))
			return err
		case err != nil:
			return err
		case oldProvider != provider:
			return fmt.Errorf("%w (%s)", ErrOtherProvider, oldProvider)
		case disabled && !enable:
			return ErrAgentDisabled
		}
		_, err = tx.Exec(ctx, `update agents set token_hash = $2, disabled_at = null where name = $1`, agent, hashToken(token))
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// errUnknownToken is what the verifier says for a token that matches no enabled agent.
var errUnknownToken = errors.New("unknown or disabled token")

// agentForToken returns the enabled agent the token belongs to.
// AgentForToken is the enabled agent a token belongs to (for the runner's API).
func AgentForToken(ctx context.Context, s *store.Store, token string) (string, error) {
	return agentForToken(ctx, s, token)
}

func agentForToken(ctx context.Context, s *store.Store, token string) (string, error) {
	var name string
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select name from agents where token_hash = $1 and disabled_at is null`,
			hashToken(token)).Scan(&name)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errUnknownToken
	}
	return name, err
}
