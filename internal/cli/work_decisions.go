package cli

import (
	"context"
	"fmt"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

// workItemCmd builds a `dits work <use> <id>` command around run.
func workItemCmd(use, short string, run func(ctx context.Context, cmd *cobra.Command, w *workops.WorkOps, wi *domain.WorkItem) error) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			w, err := openWorkOps()
			if err != nil {
				return err
			}
			defer w.Shutdown()
			ctx := context.Background()
			wi, err := w.ResolveWorkItem(ctx, args[0])
			if err != nil {
				return err
			}
			return run(ctx, cmd, w, wi)
		},
	}
}

func planDecisionCmd(use, short string, accept bool, commentFlag, done string) *cobra.Command {
	cmd := workItemCmd(use, short, func(ctx context.Context, cmd *cobra.Command, w *workops.WorkOps, wi *domain.WorkItem) error {
		plan, _ := cmd.Flags().GetString("plan-id")
		comment, _ := cmd.Flags().GetString(commentFlag)
		if _, err := w.DecidePlan(ctx, wi.ID, domain.EventID(plan), accept, comment); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"accepted": accept}, "%s plan on %s\n", done, workItemDisplayID(wi))
	})
	cmd.Flags().String("plan-id", "", "Plan ID (default: the only pending plan)")
	return cmd
}

func handoffDecisionCmd(use, short string, accept bool, commentFlag, done string) *cobra.Command {
	cmd := workItemCmd(use, short, func(ctx context.Context, cmd *cobra.Command, w *workops.WorkOps, wi *domain.WorkItem) error {
		handoff, _ := cmd.Flags().GetString("handoff-id")
		comment, _ := cmd.Flags().GetString(commentFlag)
		if _, err := w.DecideHandoff(ctx, wi.ID, domain.HandoffID(handoff), accept, comment); err != nil {
			return err
		}
		next := ""
		if accept {
			next = fmt.Sprintf("To work on it: dits work lease %s\n", workItemDisplayID(wi))
		}
		return report(cmd, wi, map[string]any{"accepted": accept}, "%s handoff of %s\n%s", done, workItemDisplayID(wi), next)
	})
	cmd.Flags().String("handoff-id", "", "Handoff ID (default: the only pending handoff to you)")
	return cmd
}

func init() {
	planAccept := planDecisionCmd("plan-accept", "Accept a proposed plan", true, "comment", "Accepted")
	planAccept.Flags().String("comment", "", "Comment")
	planReject := planDecisionCmd("plan-reject", "Reject a proposed plan", false, "reason", "Rejected")
	planReject.Flags().String("reason", "", "Reason (required)")
	planReject.MarkFlagRequired("reason")

	handoffAccept := handoffDecisionCmd("handoff-accept", "Accept a handoff addressed to you", true, "comment", "Accepted")
	handoffAccept.Flags().String("comment", "", "Comment")
	handoffReject := handoffDecisionCmd("handoff-reject", "Reject a handoff addressed to you", false, "reason", "Rejected")
	handoffReject.Flags().String("reason", "", "Reason (required)")
	handoffReject.MarkFlagRequired("reason")

	reviewComplete := workItemCmd("review-complete", "Record a verdict on a requested review", func(ctx context.Context, cmd *cobra.Command, w *workops.WorkOps, wi *domain.WorkItem) error {
		review, _ := cmd.Flags().GetString("review-id")
		verdict, _ := cmd.Flags().GetString("verdict")
		comment, _ := cmd.Flags().GetString("comment")
		updated, err := w.ReviewComplete(ctx, wi.ID, domain.ReviewID(review), verdict, comment)
		if err != nil {
			return err
		}
		q, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		next := "The item stays open.\n"
		switch {
		case q.IsDone(updated):
			next = ""
		case updated.CompletedAttempt != nil:
			next = "Next: " + closingAdvice(q, updated) + "\n"
		case wi.CompletedAttempt != nil:
			next = "It is back in the ready queue, to be redone.\n"
		}
		return report(cmd, wi, map[string]any{"verdict": verdict}, "Review of %s: %s\n%s", workItemDisplayID(wi), verdict, next)
	})
	reviewComplete.Flags().String("review-id", "", "Review ID (default: the only pending review)")
	reviewComplete.Flags().String("verdict", "", "approve, request_changes or reject (required)")
	reviewComplete.Flags().String("comment", "", "Comment")
	reviewComplete.MarkFlagRequired("verdict")

	planReject.Long = "Reject a proposed plan. The proposer sees the reason and can propose another; the item stays open."
	handoffAccept.Long = "Accept a handoff addressed to you. This does not lease the item: to work on it, lease it next."
	handoffReject.Long = "Reject a handoff addressed to you. The sender sees the reason; the item stays open for anyone to pick up."
	reviewComplete.Long = "Record a verdict on a requested review. approve lets the item be closed. request_changes and reject send completed " +
		"work back to the ready queue: use request_changes if it can be fixed, reject if the approach is wrong."
	workCmd.AddCommand(planAccept, planReject, handoffAccept, handoffReject, reviewComplete)
}

// printDecisions shows an item's plans, handoffs and reviews.
func printDecisions(wi *domain.WorkItem, who *domain.People) {
	note := func(s string) string {
		if s == "" {
			return ""
		}
		return " - " + s
	}
	if len(wi.Plans) > 0 {
		fmt.Printf("\n--- Plans (%d) ---\n", len(wi.Plans))
		for _, p := range wi.Plans {
			fmt.Printf("  [%s] %s  %s%s\n", p.Status, p.EventID, p.Summary, note(p.Comment))
			if p.Plan != "" && p.Plan != p.Summary {
				fmt.Println(indent(p.Plan))
			}
		}
	}
	if len(wi.Handoffs) > 0 {
		fmt.Printf("\n--- Handoffs (%d) ---\n", len(wi.Handoffs))
		for _, h := range wi.Handoffs {
			fmt.Printf("  [%s] %s  %s -> %s: %s%s\n", h.Status, h.ID, who.Show(h.From), who.Show(h.To), h.Context, note(h.Comment))
		}
	}
	if len(wi.Evals) > 0 {
		fmt.Printf("\n--- Evals (%d) ---\n", len(wi.Evals))
		for _, e := range wi.Evals {
			state := e.Verdict
			if state == "" {
				state = domain.DecisionPending
			}
			fmt.Printf("  [%s] %s  %s%s\n", state, e.EvalID, e.Scope, note(e.Summary))
			if about := e.Instructions(); about != "" {
				fmt.Println(indent(about))
			}
			if len(e.Metrics) > 0 {
				fmt.Println(indent("Metrics: " + string(e.Metrics)))
			}
		}
	}
	if len(wi.Reviews) > 0 {
		fmt.Printf("\n--- Reviews (%d) ---\n", len(wi.Reviews))
		for _, r := range wi.Reviews {
			state := r.Verdict
			if state == "" {
				state = domain.DecisionPending
			} else {
				state += " by " + who.Show(r.ReviewedBy)
			}
			if r.Stale {
				state += ", before the latest changes"
			}
			fmt.Printf("  [%s] %s  %s%s\n", state, r.ID, r.Scope, note(r.Comment))
		}
	}
}
