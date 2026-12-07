package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// ReviewHandler is the review endpoint: MCP apart from /mcp, whose bearer token is a
// running review's or arbitration's own (made for that session, only its hash kept, void once it
// answered or its session ended). A reviewer's token reaches one tool, submit_review; an
// arbiter's one tool, submit_arbitration, and a verifier's, submit_verification: no issue, claim
// or board, no other review.
func ReviewHandler(s *store.Store, log *slog.Logger, version, listen string, public func(repo string) bool) http.Handler {
	reviewer := mcp.NewServer(&mcp.Implementation{Name: "review", Version: version}, nil)
	reviewer.AddReceivingMiddleware(logCalls(log))
	// Honest hints: it records an answer of this review only (not destructive, nothing outside).
	hints := &mcp.ToolAnnotations{DestructiveHint: new(bool), OpenWorldHint: new(bool)}
	mcp.AddTool(reviewer, &mcp.Tool{
		Name:        "submit_review",
		Annotations: hints,
		Description: "Send your review: stage review with verdict, findings, checked, skipped and spec_unclear (its answer shows " +
			"the pull request's description); then stage notes with one note per claim of it the diff does not support.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in reviews.Submission) (*mcp.CallToolResult, reviews.Answer, error) {
		id := agentOf(req) // the review this token belongs to
		if id == "" {
			return nil, reviews.Answer{}, errNoAgent
		}
		ans, err := reviews.Submit(ctx, s, id, in, public)
		return toolResult(log, "submit_review", id, ans, err)
	})
	arbiter := mcp.NewServer(&mcp.Implementation{Name: "review", Version: version}, nil)
	arbiter.AddReceivingMiddleware(logCalls(log))
	mcp.AddTool(arbiter, &mcp.Tool{
		Name:        "submit_arbitration",
		Annotations: hints,
		Description: "Send your decision on the disputed finding: verdict upheld, dropped or spec_unclear, the reason, and for spec_unclear the owner's question.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in reviews.Arbitration) (*mcp.CallToolResult, reviews.Answer, error) {
		id := agentOf(req)
		if id == "" {
			return nil, reviews.Answer{}, errNoAgent
		}
		ans, err := reviews.Arbitrate(ctx, s, id, in)
		return toolResult(log, "submit_arbitration", id, ans, err)
	})
	verifier := mcp.NewServer(&mcp.Implementation{Name: "review", Version: version}, nil)
	verifier.AddReceivingMiddleware(logCalls(log))
	mcp.AddTool(verifier, &mcp.Tool{
		Name:        "submit_verification",
		Annotations: hints,
		Description: "Send your verdict on the finding: still_open (with the file and line where it holds) or fixed, and the reason.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in reviews.Verification) (*mcp.CallToolResult, reviews.Answer, error) {
		id := agentOf(req)
		if id == "" {
			return nil, reviews.Answer{}, errNoAgent
		}
		ans, err := reviews.Verify(ctx, s, id, in)
		return toolResult(log, "submit_verification", id, ans, err)
	})
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if ti := auth.TokenInfoFromContext(r.Context()); ti != nil {
			switch ti.Extra["kind"] {
			case "arbiter":
				return arbiter
			case "verify":
				return verifier
			}
		}
		return reviewer
	}, &mcp.StreamableHTTPOptions{Stateless: true, Logger: log})
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		id, kind, err := reviews.ForToken(ctx, s, token)
		if errors.Is(err, reviews.ErrUnknown) {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		if err != nil {
			log.Error("review: could not check a token", "err", err)
			return nil, errors.New("the coordinator could not check the token")
		}
		return &auth.TokenInfo{UserID: id, Extra: map[string]any{"kind": kind}}, nil
	}
	authed := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
	_, port, _ := net.SplitHostPort(listen)
	return logRefusals(log, http.NewCrossOriginProtection().Handler(localOnly(port, authed)))
}

// toolResult turns a refusal into a tool error the session can read and correct.
func toolResult(log *slog.Logger, tool, id string, ans reviews.Answer, err error) (*mcp.CallToolResult, reviews.Answer, error) {
	if errors.Is(err, reviews.ErrRefused) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, ans, nil
	}
	if err != nil {
		log.Error("review: "+tool+" failed", "review", id, "err", err)
		return nil, ans, errors.New("the coordinator could not record it; call " + tool + " again with the same content")
	}
	return nil, ans, nil
}
