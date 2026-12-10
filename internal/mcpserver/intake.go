package mcpserver

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/white07S/coordinator-core/internal/intake"
)

// IntakeTools registers task submission.
func IntakeTools(service *intake.Service, log *slog.Logger) func(*mcp.Server) {
	return func(srv *mcp.Server) {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "submit_task",
			Description: "Submit a Task form to a watched repository. Reuse the request_id UUID on retries. Returns refused or failed with a reason, created with its issue number, or accepted_pending; retry to obtain the number. A warning says what to put right in an accepted task (an empty Touches means everything). Blocked by accepts #12, owner/repo#12, and request:<uuid> for a pending task.",
		}, func(ctx context.Context, req *mcp.CallToolRequest, task intake.Task) (*mcp.CallToolResult, intake.Result, error) {
			if service == nil {
				return nil, intake.Result{}, errors.New("intake is not configured")
			}
			agent, err := requireAgent(req)
			if err != nil {
				return nil, intake.Result{}, err
			}
			result, err := service.Submit(ctx, agent, task)
			if err != nil {
				return nil, result, agentError(log, "submit_task", err)
			}
			if result.Status == "refused" || result.Status == "failed" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: result.Reason}}}, result, nil
			}
			return nil, result, nil
		})
	}
}
