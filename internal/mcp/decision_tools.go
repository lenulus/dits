package mcp

import (
	"context"

	"github.com/lenulus/pf/internal/domain"
	"github.com/lenulus/pf/internal/workops"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// registerDecisionTools adds the tools that propose and decide plans, answer
// handoffs, and request and complete reviews.
func registerDecisionTools(s *server.MCPServer, cfg Config) {
	// add registers a tool that acts on the work item given by "id".
	add := func(name, desc string, run func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error), opts ...mcp.ToolOption) {
		opts = append([]mcp.ToolOption{mcp.WithDescription(desc), mcp.WithString("id", mcp.Required())}, opts...)
		s.AddTool(newTool(name, opts...), withOps(cfg, func(ctx context.Context, w *workops.WorkOps, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			id, errR, _ := resolveID(ctx, w, req)
			if errR != nil {
				return errR, nil
			}
			res, err := run(ctx, w, id, req)
			if err != nil {
				return errResult(err)
			}
			return jsonResult(res)
		}))
	}

	add("dits_work_plan", "Propose a plan for a work item.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Plan(ctx, id, req.GetString("summary", ""), req.GetString("plan", ""))
		},
		mcp.WithString("summary", mcp.Description("The plan in one line"), mcp.Required()), mcp.WithString("plan", mcp.Description("The plan, in as many lines as needed"), mcp.Required()))

	planID := mcp.WithString("plan_id", mcp.Description("Defaults to the only pending plan."))
	add("dits_work_plan_accept", "Accept a proposed plan.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.DecidePlan(ctx, id, domain.EventID(req.GetString("plan_id", "")), true, req.GetString("comment", ""))
		},
		planID, mcp.WithString("comment", mcp.Description("Comment for others to read")))
	add("dits_work_plan_reject", "Reject a proposed plan.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.DecidePlan(ctx, id, domain.EventID(req.GetString("plan_id", "")), false, req.GetString("reason", ""))
		},
		planID, mcp.WithString("reason", mcp.Description("Why, for others to read"), mcp.Required()))

	handoffID := mcp.WithString("handoff_id", mcp.Description("Defaults to the only pending handoff to you."))
	add("dits_work_handoff_accept", "Accept a handoff addressed to you. Does not lease the item.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.DecideHandoff(ctx, id, domain.HandoffID(req.GetString("handoff_id", "")), true, req.GetString("comment", ""))
		},
		handoffID, mcp.WithString("comment", mcp.Description("Comment for others to read")))
	add("dits_work_handoff_reject", "Reject a handoff addressed to you.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.DecideHandoff(ctx, id, domain.HandoffID(req.GetString("handoff_id", "")), false, req.GetString("reason", ""))
		},
		handoffID, mcp.WithString("reason", mcp.Description("Why, for others to read"), mcp.Required()))

	add("dits_work_review", "Request a human review of a work item.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.Review(ctx, id, req.GetString("scope", ""))
		},
		mcp.WithString("scope", mcp.Description("What to look at or judge"), mcp.Required()))
	add("dits_work_review_complete", "Record a human reviewer's verdict on a requested review. Use only to relay a decision a person has made; for machine judgment use dits_work_eval_complete.",
		func(ctx context.Context, w *workops.WorkOps, id domain.WorkItemID, req mcp.CallToolRequest) (any, error) {
			return w.ReviewComplete(ctx, id, domain.ReviewID(req.GetString("review_id", "")), req.GetString("verdict", ""), req.GetString("comment", ""))
		},
		mcp.WithString("review_id", mcp.Description("Defaults to the only pending review.")),
		mcp.WithString("verdict", mcp.Required(), mcp.Description("approve | request_changes | reject")),
		mcp.WithString("comment", mcp.Description("Comment for others to read")))
}
