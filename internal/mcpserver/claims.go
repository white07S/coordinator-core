package mcpserver

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/requests"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// agentError is what an agent is told when a call fails: the coordinator's refusals as they are
// (they are written for agents), an unknown outcome with what to do, and anything else as an
// internal error, logged in full here and never passed on (it may carry database detail).
func agentError(log *slog.Logger, tool string, err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{claims.ErrReleased, claims.ErrHandoff, claims.ErrSessionClaim, claims.ErrNotYours,
		claims.ErrSessionEnded, requests.ErrRequestReused, requests.ErrBadRequest, errNoAgent} {
		if errors.Is(err, known) {
			return err
		}
	}
	if errors.Is(err, store.ErrOutcomeUnknown) {
		return errors.New("the outcome is unknown: call again with the same request_id")
	}
	log.Error("mcp: tool failed", "tool", tool, "err", err)
	return errors.New("internal error in the coordinator; try again later")
}

// errNoAgent is what a tool says when it is reached without an authenticated agent (a handler
// mounted without the token check): it refuses rather than act for no one.
var errNoAgent = errors.New("no authenticated agent")

// requireAgent is the agent a tool acts for, or errNoAgent.
func requireAgent(req *mcp.CallToolRequest) (string, error) {
	if a := agentOf(req); a != "" {
		return a, nil
	}
	return "", errNoAgent
}

type claimNextIn struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"the session's id; leave empty for a session you started yourself: one is registered"`
	RequestID string `json:"request_id" jsonschema:"a fresh random UUID you make for this call (like 3f2b8c1e-5a7d-4e0f-9b21-6c4d8e2a1f37, not a name), reused only when you retry this same call"`
}

type tokenIn struct {
	ClaimID string `json:"claim_id"`
	Fence   int64  `json:"fence" jsonschema:"the fence claim_next gave you"`
}

type answerIn struct {
	ClaimID string                 `json:"claim_id"`
	Fence   int64                  `json:"fence"`
	Answers []reviews.WorkerAnswer `json:"answers"`
}

type releaseIn struct {
	ClaimID   string `json:"claim_id"`
	Fence     int64  `json:"fence"`
	RequestID string `json:"request_id" jsonschema:"a fresh random UUID you make for this call (like 3f2b8c1e-5a7d-4e0f-9b21-6c4d8e2a1f37, not a name), reused only when you retry this same call"`
	Reason    string `json:"reason,omitempty" jsonschema:"why, for the issue's comment"`
}

type handoffIn struct {
	ClaimID   string   `json:"claim_id"`
	Fence     int64    `json:"fence"`
	RequestID string   `json:"request_id" jsonschema:"a fresh random UUID you make for this call (like 3f2b8c1e-5a7d-4e0f-9b21-6c4d8e2a1f37, not a name), reused only when you retry this same call"`
	Commit    string   `json:"commit" jsonschema:"the full sha of your branch's head (git rev-parse HEAD), committed and not pushed"`
	Files     []string `json:"files" jsonschema:"the files your branch changes (git diff --no-renames --name-only origin/main...HEAD)"`
}

type endSessionIn struct {
	SessionID string `json:"session_id"`
	ClaimID   string `json:"claim_id,omitempty" jsonschema:"the claim you are working on, if any"`
	Fence     int64  `json:"fence,omitempty" jsonschema:"its fence"`
	RequestID string `json:"request_id" jsonschema:"a fresh random UUID you make for this call (like 3f2b8c1e-5a7d-4e0f-9b21-6c4d8e2a1f37, not a name), reused only when you retry this same call"`
}

type heartbeatOut struct {
	LeaseSeconds   int64               `json:"lease_seconds"`
	SpecAmendments []reviews.Amendment `json:"spec_amendments,omitempty" jsonschema:"the current SPEC amendments: apply these before fixing or answering findings; repeated on each fix heartbeat"`
	WrapUp         string              `json:"wrap_up,omitempty" jsonschema:"present when the claim's sessions reached their token ceiling: finish now"`
}

type okOut struct {
	OK bool `json:"ok"`
}

// ClaimTools registers claim_next, heartbeat, release and end_session.
func ClaimTools(svc *claims.Service, log *slog.Logger) func(*mcp.Server) {
	return func(srv *mcp.Server) {
		mcp.AddTool(srv, &mcp.Tool{
			Name: "answer_findings",
			Description: "Answer the blocking findings of the independent review of your pull request, each once per " +
				"round: fixed (with the commit) or disputed (with the reason and the evidence: a test, a command and its output, " +
				"or the SPEC or RULE line). A dispute is settled by the reviewer's reproducer or one arbiter, and the decision is final.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, in answerIn) (*mcp.CallToolResult, okOut, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, okOut{}, err
			}
			err = reviews.AnswerFindings(ctx, svc.Store, agent, in.ClaimID, in.Fence, in.Answers)
			if errors.Is(err, reviews.ErrRefused) {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, okOut{}, nil
			}
			return nil, okOut{OK: err == nil}, agentError(log, "answer_findings", err)
		})
		mcp.AddTool(srv, &mcp.Tool{
			Name: "claim_next",
			Description: "Take the next issue to work on: yours first, then unassigned ones. Returns the claim " +
				"(claim_id, fence, branch) or why there is none, and your session_id. Pass that session_id on every later " +
				"claim_next and end_session of this session; keep the claim_id and fence: every call on the claim needs them. " +
				"Send heartbeat every 5 minutes; the claim lapses after lease_seconds without one.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, in claimNextIn) (*mcp.CallToolResult, claims.Next, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, claims.Next{}, err
			}
			out, err := svc.ClaimNext(ctx, agent, in.SessionID, in.RequestID)
			return nil, out, agentError(log, "claim_next", err)
		})
		mcp.AddTool(srv, &mcp.Tool{
			Name: "heartbeat",
			Description: "Keep your claim: call every 5 minutes. Refused once the claim is no longer yours: then stop working on the issue. " +
				"During an active fix round it returns spec_amendments: apply them before answering findings or pushing. " +
				"If the answer has wrap_up, your sessions reached their token ceiling: push what you have and open the pull request, or release the issue.",
			Annotations: &mcp.ToolAnnotations{IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, in tokenIn) (*mcp.CallToolResult, heartbeatOut, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, heartbeatOut{}, err
			}
			beat, err := svc.Heartbeat(ctx, agent, in.ClaimID, in.Fence)
			if errors.Is(err, claims.ErrReleased) {
				amendments, fixErr := reviews.FixHeartbeat(ctx, svc.Store, agent, in.ClaimID, in.Fence)
				if errors.Is(fixErr, reviews.ErrRefused) {
					fixErr = claims.ErrReleased
				}
				return nil, heartbeatOut{SpecAmendments: amendments}, agentError(log, "heartbeat", fixErr)
			}
			return nil, heartbeatOut{LeaseSeconds: beat.LeaseSeconds, WrapUp: beat.WrapUp}, agentError(log, "heartbeat", err)
		})
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "release",
			Description: "Give your issue back: it returns to Todo for someone else.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, in releaseIn) (*mcp.CallToolResult, okOut, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, okOut{}, err
			}
			err = svc.Release(ctx, agent, in.ClaimID, in.Fence, in.RequestID, in.Reason)
			return nil, okOut{OK: err == nil}, agentError(log, "release", err)
		})
		mcp.AddTool(srv, &mcp.Tool{
			Name: "handoff_push",
			Description: "Hand your committed branch to a maintainer for the push, when it changes .github/workflows (your " +
				"GitHub token may not push those). Commit everything first and do not push; a maintainer pushes it and opens " +
				"the pull request, which is then yours as usual. Refused when no file is under .github/workflows/.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, in handoffIn) (*mcp.CallToolResult, okOut, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, okOut{}, err
			}
			err = svc.Handoff(ctx, agent, in.ClaimID, in.Fence, in.RequestID, in.Commit, in.Files)
			return nil, okOut{OK: err == nil}, agentError(log, "handoff_push", err)
		})
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "end_session",
			Description: "End your session. If you hold a claim you are working on, give its claim_id and fence: the issue is released.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, in endSessionIn) (*mcp.CallToolResult, okOut, error) {
			agent, err := requireAgent(req)
			if err != nil {
				return nil, okOut{}, err
			}
			err = svc.EndSession(ctx, agent, in.SessionID, in.ClaimID, in.Fence, in.RequestID)
			return nil, okOut{OK: err == nil}, agentError(log, "end_session", err)
		})
	}
}
