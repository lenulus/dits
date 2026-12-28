package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

var workLeaseCmd = &cobra.Command{
	Use:        "lease <id> | --next",
	Short:      "Claim an item so nobody else works on it, until the lease expires",
	Long:       "Claim an item so nobody else works on it. The lease lasts 30 minutes unless the kind's lease policy says otherwise; the output gives the time it expires. Keep it with checkpoint or lease-renew.\n\nIf the project has a server, the server grants the lease, so nobody else can have it. This command, and those that start, checkpoint, finish or release work, sync by themselves.\n\nWith --next, you get the item to do next and its description: your own interrupted work first, then what is assigned to you, then the first of dits work ready that is not meant for someone else. Agents that ask at the same time get different items. It fails if you still hold another item, if all work is finished, or if nothing is free. Add --wait to wait for an item in that last case, for up to 100 seconds or, for example, --wait=10m. There is no need to run ready, list or sync in a loop. The exit status is 3 if nothing is free yet, and 4 if there is no unfinished work.",
	SuggestFor: []string{"claim", "take", "acquire", "pick"},
	Args: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("wait") {
			if len(args) == 1 {
				if _, err := time.ParseDuration(args[0]); err == nil {
					return fmt.Errorf("write it with an equals sign: --wait=%s", args[0])
				}
			}
			if next, _ := cmd.Flags().GetBool("next"); !next {
				return errors.New("--wait goes with --next only")
			}
			if wait, _ := cmd.Flags().GetDuration("wait"); wait <= 0 {
				return errors.New("--wait must be more than 0")
			}
		}
		if next, _ := cmd.Flags().GetBool("next"); next != (len(args) == 0) || len(args) > 1 {
			return errors.New("give either the ID of one item, or --next for the one to do next")
		}
		if cmd.Flags().Changed("kind") && len(args) > 0 {
			return errors.New("--kind goes with --next only")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		offline, _ := cmd.Flags().GetBool("offline")
		var res *workops.LeaseResult
		if len(args) == 0 {
			kind, _ := cmd.Flags().GetString("kind")
			wait, _ := cmd.Flags().GetDuration("wait")
			res, err = w.LeaseNext(ctx, kind, offline, wait)
			if errors.As(err, new(*workops.NothingFreeError)) {
				if wait > 0 {
					err = fmt.Errorf("waited %s, but %w. See who and what with: dits work list. To go on waiting, run this again", wait, err)
				} else {
					err = fmt.Errorf("%w. See who and what with: dits work list. To wait for an item, add --wait", err)
				}
			}
		} else {
			var wi *domain.WorkItem
			if wi, err = w.ResolveWorkItem(ctx, args[0]); err == nil {
				res, err = w.Lease(ctx, wi.ID, offline)
			}
		}
		if err != nil {
			return err
		}
		who, err := w.People(ctx)
		if err != nil {
			return err
		}
		fields := map[string]any{"lease_id": res.LeaseID, "lease_expires_at": res.LeaseExpiresAt, "attempt_id": res.AttemptID}
		about := ""
		if len(args) == 0 { // the caller does not know the item yet
			q, err := w.Queue(ctx)
			if err != nil {
				return err
			}
			fields["item"] = workops.ItemView{Item: *res.WorkItem, Queue: q}
			about = describe(res.WorkItem)
		}
		return report(cmd, res.WorkItem, fields, "Leased %s until %s, %s from now (a checkpoint renews it)\n%s%s",
			workItemDisplayID(res.WorkItem), res.LeaseExpiresAt.Format(time.RFC3339), time.Until(res.LeaseExpiresAt).Round(time.Second), about, afterLease(res.Before, who))
	},
}

var workLeaseRenewCmd = &cobra.Command{
	Use:        "lease-renew <id>",
	SuggestFor: []string{"renew", "extend", "heartbeat"},
	Short:      "Extend your active lease on a work item",
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		duration, _ := cmd.Flags().GetDuration("duration")
		if cmd.Flags().Changed("duration") && duration < time.Second {
			return fmt.Errorf("--duration must be at least 1s")
		}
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
		res, err := w.LeaseRenew(ctx, wi.ID, int(duration.Seconds()))
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"lease_expires_at": res.LeaseExpiresAt}, "Lease on %s expires %s\n", workItemDisplayID(wi), res.LeaseExpiresAt.Format(time.RFC3339))
	},
}

var workLeaseReleaseCmd = &cobra.Command{
	Use:        "lease-release <id>",
	Short:      "Give up your lease before it expires",
	SuggestFor: []string{"release", "unlease", "unclaim"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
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
		if _, err := w.LeaseRelease(ctx, wi.ID, reason); err != nil {
			return err
		}
		return report(cmd, wi, nil, "Released lease on %s\n", workItemDisplayID(wi))
	},
}

var workStartCmd = &cobra.Command{
	Use:   "start <id>",
	Short: "Begin another attempt at an item, after one failed",
	Long:  "Begin another attempt at an item that you have leased, after one failed. The first attempt begins with the lease. If one is running, this changes nothing.",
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
		res, err := w.Start(ctx, wi.ID)
		if err != nil {
			return err
		}
		text := "Started attempt %s on %s\n"
		if res.Already {
			text = "Attempt %s on %s is running already; carry on\n"
		}
		return report(cmd, wi, map[string]any{"attempt_id": res.AttemptID}, text, res.AttemptID, workItemDisplayID(wi))
	},
}

var workCompleteCmd = &cobra.Command{
	Use:        "complete <id>",
	Short:      "Finish an item: end your attempt as done and close it",
	Long:       "Finish an item: end your attempt as done, close the item so that those waiting for it can start, and release your lease. Do it once the result is checked and in place, such as merged.\n\nThe item stays open if the project requires approvals for its kind, if a review was requested and has no verdict yet, or with --keep-open. The output says what it needs then.",
	SuggestFor: []string{"done", "finish"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		summary, _ := cmd.Flags().GetString("summary")
		keepOpen, _ := cmd.Flags().GetBool("keep-open")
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
		before, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		res, err := w.Complete(ctx, wi.ID, summary, keepOpen)
		if err != nil {
			return err
		}
		out := map[string]any{"attempt_id": res.AttemptID, "status": res.WorkItem.Status}
		if res.OpenBecause != "" {
			q, err := w.Queue(ctx)
			if err != nil {
				return err
			}
			next := ""
			if res.CanClose || q.ApprovalsNeeded(res.WorkItem) > 0 {
				next = "Next: " + closingAdvice(q, res.WorkItem) + "\n"
			}
			out["open_because"] = res.OpenBecause
			return report(cmd, res.WorkItem, out, "Completed attempt %s on %s and released the lease\nThe item stays open: %s\n%s",
				res.AttemptID, workItemDisplayID(res.WorkItem), res.OpenBecause, next)
		}
		freed, err := readyAfter(ctx, w, before)
		if err != nil {
			return err
		}
		out["now_ready"] = freed
		return report(cmd, res.WorkItem, out, "Completed and closed %s, and released the lease\n%s", workItemDisplayID(res.WorkItem), nowReady(freed))
	},
}

var workFailCmd = &cobra.Command{
	Use:   "fail <id>",
	Short: "End your attempt as failed",
	Long:  "End your attempt as failed. Without --retryable, the item leaves the ready queue until someone reopens it.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		errMsg, _ := cmd.Flags().GetString("error")
		retryable, _ := cmd.Flags().GetBool("retryable")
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
		attemptID := ""
		if wi.CurrentAttempt != nil {
			attemptID = string(*wi.CurrentAttempt)
		}
		if _, err := w.Fail(ctx, wi.ID, errMsg, retryable); err != nil {
			return err
		}
		text := fmt.Sprintf("Failed attempt %s on %s\n", attemptID, workItemDisplayID(wi))
		if !retryable {
			text += fmt.Sprintf("Not retryable: out of the ready queue until reopened (dits work reopen %s)\n", workItemDisplayID(wi))
		}
		if wi.LeaseHolder != nil && *wi.LeaseHolder == w.ActorID() {
			text += fmt.Sprintf("You still hold the lease. Try again: dits work start %s, or let others: dits work lease-release %s\n", workItemDisplayID(wi), workItemDisplayID(wi))
		}
		return report(cmd, wi, map[string]any{"attempt_id": attemptID, "retryable": retryable}, "%s", text)
	},
}

var workCheckpointCmd = &cobra.Command{
	Use:        "checkpoint <id>",
	Short:      "Record progress on your attempt; also renews your lease",
	Long:       "Record progress on your attempt. This also renews your lease; the output gives the time it now expires.",
	SuggestFor: []string{"progress"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		summary, _ := cmd.Flags().GetString("summary")
		progress, _ := cmd.Flags().GetFloat64("progress")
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
		updated, err := w.Checkpoint(ctx, wi.ID, summary, progress)
		if err != nil {
			return err
		}
		text := fmt.Sprintf("Checkpoint on %s: %s%s\n", workItemDisplayID(wi), percent(progress), summary)
		if updated.LeaseExpiresAt != nil {
			text += fmt.Sprintf("Lease expires %s\n", updated.LeaseExpiresAt.Format(time.RFC3339))
		}
		return report(cmd, wi, map[string]any{"lease_expires_at": updated.LeaseExpiresAt}, "%s", text)
	},
}

var workBlockCmd = &cobra.Command{
	Use:   "block <id>",
	Short: "Mark an item as unable to proceed",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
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
		if _, err := w.Block(ctx, wi.ID, reason); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"blocked": true}, "Blocked %s: %s\n", workItemDisplayID(wi), reason)
	},
}

var workUnblockCmd = &cobra.Command{
	Use:   "unblock <id>",
	Short: "Clear a block",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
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
		if _, err := w.Unblock(ctx, wi.ID, reason); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"blocked": false}, "Unblocked %s\n", workItemDisplayID(wi))
	},
}

var workObserveCmd = &cobra.Command{
	Use:   "observe <id>",
	Short: "Record something you noticed",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		summary, _ := cmd.Flags().GetString("summary")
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
		if _, err := w.Observe(ctx, wi.ID, summary); err != nil {
			return err
		}
		return report(cmd, wi, nil, "Observed: %s\n", summary)
	},
}

var workFindingCmd = &cobra.Command{
	Use:   "finding <id>",
	Short: "Record a conclusion, with how confident you are",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		statement, _ := cmd.Flags().GetString("statement")
		confidence, _ := cmd.Flags().GetFloat64("confidence")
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
		evidence, _ := cmd.Flags().GetStringSlice("evidence")
		if _, err := w.Finding(ctx, wi.ID, statement, confidence, evidence...); err != nil {
			return err
		}
		return report(cmd, wi, nil, "Finding [%.0f%%]: %s\n", confidence*100, statement)
	},
}

var workFindingRetractCmd = &cobra.Command{
	Use:   "finding-retract <id>",
	Short: "Take back a finding that turned out to be wrong",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		finding, _ := cmd.Flags().GetString("finding-id")
		reason, _ := cmd.Flags().GetString("reason")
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
		if _, err := w.RetractFinding(ctx, wi.ID, finding, reason); err != nil {
			return err
		}
		return report(cmd, wi, nil, "Retracted a finding on %s: %s\n", workItemDisplayID(wi), reason)
	},
}

var workPlanCmd = &cobra.Command{
	Use:   "plan <id>",
	Short: "Propose a plan for someone to accept or reject",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		summary, _ := cmd.Flags().GetString("summary")
		plan, _ := cmd.Flags().GetString("plan")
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
		updated, err := w.Plan(ctx, wi.ID, summary, plan)
		if err != nil {
			return err
		}
		fields := map[string]any{}
		if n := len(updated.Plans); n > 0 {
			fields["plan_id"] = updated.Plans[n-1].EventID
		}
		return report(cmd, wi, fields, "Plan proposed: %s\n", summary)
	},
}

var workHandoffCmd = &cobra.Command{
	Use:   "handoff <id>",
	Short: "Offer an item to another actor",
	Long:  "Offer an item to another actor, who answers with handoff-accept or handoff-reject. --to takes their name or actor ID; see: dits identity list",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		to, _ := cmd.Flags().GetString("to")
		ctxText, _ := cmd.Flags().GetString("context")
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
		actor, err := w.FindActor(ctx, to)
		if err != nil {
			return err
		}
		res, err := w.Handoff(ctx, wi.ID, actor, ctxText)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"handoff_id": res.HandoffID, "to": actor}, "Handed off %s to %s (%s)\n", workItemDisplayID(wi), to, res.HandoffID)
	},
}

var workReviewCmd = &cobra.Command{
	Use:   "review <id>",
	Short: "Ask for a review by a person",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		scope, _ := cmd.Flags().GetString("scope")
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
		res, err := w.Review(ctx, wi.ID, scope)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"review_id": res.ReviewID}, "Review requested on %s (%s): %s\n", workItemDisplayID(wi), res.ReviewID, scope)
	},
}

var workEvalRequestCmd = &cobra.Command{
	Use:   "eval-request <id>",
	Short: "Ask for an automated evaluation",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		scope, _ := cmd.Flags().GetString("scope")
		subjectRef, _ := cmd.Flags().GetString("subject")
		subjectKind, _ := cmd.Flags().GetString("subject-kind")
		rubricRef, _ := cmd.Flags().GetString("rubric-ref")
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
		res, err := w.EvalRequest(ctx, wi.ID, scope, subjectKind, subjectRef, rubricRef)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"eval_id": res.EvalID}, "Eval requested on %s (%s): %s\n", workItemDisplayID(wi), res.EvalID, scope)
	},
}

var workEvalCompleteCmd = &cobra.Command{
	Use:   "eval-complete <id>",
	Short: "Record the verdict of an evaluation",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		evalID, _ := cmd.Flags().GetString("eval-id")
		subjectRef, _ := cmd.Flags().GetString("subject")
		subjectKind, _ := cmd.Flags().GetString("subject-kind")
		rubricRef, _ := cmd.Flags().GetString("rubric-ref")
		verdict, _ := cmd.Flags().GetString("verdict")
		summary, _ := cmd.Flags().GetString("summary")
		metricsRaw, _ := cmd.Flags().GetString("metrics")
		metricsFile, _ := cmd.Flags().GetString("metrics-file")

		var metricsJSON json.RawMessage
		if metricsFile != "" {
			data, err := os.ReadFile(metricsFile)
			if err != nil {
				return fmt.Errorf("reading metrics file: %w", err)
			}
			if !json.Valid(data) {
				return fmt.Errorf("metrics file is not valid JSON")
			}
			metricsJSON = data
		} else if metricsRaw != "" {
			if !json.Valid([]byte(metricsRaw)) {
				return fmt.Errorf("--metrics value is not valid JSON")
			}
			metricsJSON = json.RawMessage(metricsRaw)
		}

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
		res, err := w.EvalComplete(ctx, wi.ID, evalID, subjectKind, subjectRef, rubricRef, verdict, summary, metricsJSON)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"eval_id": res.EvalID, "verdict": verdict}, "Eval completed on %s: %s\n", workItemDisplayID(wi), verdict)
	},
}

var workRetainCmd = &cobra.Command{
	Use:   "retain <id>",
	Short: "Accept an output, such as an attempt, as the result",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		subjectRef, _ := cmd.Flags().GetString("subject")
		subjectKind, _ := cmd.Flags().GetString("subject-kind")
		reason, _ := cmd.Flags().GetString("reason")
		evalRef, _ := cmd.Flags().GetString("eval-ref")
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
		if _, err := w.Retain(ctx, wi.ID, subjectKind, subjectRef, reason, evalRef); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"subject_kind": subjectKind, "subject": subjectRef}, "Retained %s %s on %s\n", subjectKind, subjectRef, workItemDisplayID(wi))
	},
}

var workDiscardCmd = &cobra.Command{
	Use:   "discard <id>",
	Short: "Reject an output, such as an attempt",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		subjectRef, _ := cmd.Flags().GetString("subject")
		subjectKind, _ := cmd.Flags().GetString("subject-kind")
		reason, _ := cmd.Flags().GetString("reason")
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
		if _, err := w.Discard(ctx, wi.ID, subjectKind, subjectRef, reason); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"subject_kind": subjectKind, "subject": subjectRef}, "Discarded %s %s on %s\n", subjectKind, subjectRef, workItemDisplayID(wi))
	},
}

func init() {
	workLeaseCmd.Flags().Bool("next", false, "Lease the item you should do next, and show it")
	workLeaseCmd.Flags().Duration("wait", 0, "With --next: if nothing is free, wait for up to 100s, or for --wait=<duration>")
	workLeaseCmd.Flags().Lookup("wait").NoOptDefVal = "100s" // agents' commands often end after 120
	workLeaseCmd.Flags().StringP("kind", "k", "", "With --next: only items of this kind")
	workLeaseCmd.Flags().Bool("offline", false, "Lease without asking the server; someone else may do the same")
	workCmd.AddCommand(workLeaseCmd)
	workCmd.AddCommand(workLeaseRenewCmd)
	workCmd.AddCommand(workLeaseReleaseCmd)
	workCmd.AddCommand(workStartCmd)
	workCmd.AddCommand(workCompleteCmd)
	workCmd.AddCommand(workFailCmd)
	workCmd.AddCommand(workCheckpointCmd)
	workCmd.AddCommand(workBlockCmd)
	workCmd.AddCommand(workUnblockCmd)
	workCmd.AddCommand(workObserveCmd)
	workCmd.AddCommand(workFindingCmd)
	workCmd.AddCommand(workFindingRetractCmd)
	workCmd.AddCommand(workPlanCmd)
	workCmd.AddCommand(workHandoffCmd)
	workCmd.AddCommand(workReviewCmd)
	workCmd.AddCommand(workEvalRequestCmd)
	workCmd.AddCommand(workEvalCompleteCmd)
	workCmd.AddCommand(workRetainCmd)
	workCmd.AddCommand(workDiscardCmd)

	workLeaseRenewCmd.Flags().Duration("duration", 0, "Time from now until expiry, e.g. 30m (default: the kind's lease policy)")
	workLeaseReleaseCmd.Flags().String("reason", "", "Release reason")

	workCompleteCmd.Flags().String("summary", "", "Completion summary")
	workCompleteCmd.Flags().Bool("keep-open", false, "Do not close the item, because someone has to judge the result first")

	workFailCmd.Flags().String("error", "", "Error message (required)")
	workFailCmd.Flags().Bool("retryable", false, "The work can be tried again; otherwise it leaves the ready queue until reopened")
	workFailCmd.MarkFlagRequired("error")

	workCheckpointCmd.Flags().StringP("summary", "s", "", "Checkpoint summary (required)")
	workCheckpointCmd.Flags().Float64P("progress", "p", 0, "Progress (0.0 - 1.0)")
	workCheckpointCmd.MarkFlagRequired("summary")

	workBlockCmd.Flags().StringP("reason", "r", "", "Block reason (required)")
	workBlockCmd.MarkFlagRequired("reason")

	workUnblockCmd.Flags().String("reason", "", "Unblock reason")

	workObserveCmd.Flags().StringP("summary", "s", "", "Observation summary (required)")
	workObserveCmd.MarkFlagRequired("summary")

	workFindingCmd.Flags().StringP("statement", "s", "", "Finding statement (required)")
	workFindingCmd.Flags().Float64P("confidence", "c", 0.5, "Confidence (0.0 - 1.0)")
	workFindingCmd.Flags().StringSlice("evidence", nil, "Attached files that show it, by name or artifact ID")
	workFindingCmd.MarkFlagRequired("statement")

	workFindingRetractCmd.Flags().String("finding-id", "", "ID from 'dits work show'; can be left out if there is only one")
	workFindingRetractCmd.Flags().StringP("reason", "r", "", "Why it is wrong (required)")
	workFindingRetractCmd.MarkFlagRequired("reason")

	workPlanCmd.Flags().StringP("summary", "s", "", "Plan summary (required)")
	workPlanCmd.Flags().String("plan", "", "Plan text (required)")
	workPlanCmd.MarkFlagRequired("summary")
	workPlanCmd.MarkFlagRequired("plan")

	workHandoffCmd.Flags().String("to", "", "Actor ID (required)")
	workHandoffCmd.Flags().String("context", "", "Handoff context (required)")
	workHandoffCmd.MarkFlagRequired("to")
	workHandoffCmd.MarkFlagRequired("context")

	workReviewCmd.Flags().StringP("scope", "s", "", "Review scope (required)")
	workReviewCmd.MarkFlagRequired("scope")

	workEvalRequestCmd.Flags().StringP("scope", "s", "", "Eval scope (required)")
	workEvalRequestCmd.Flags().String("subject", "", "ID of what is judged")
	workEvalRequestCmd.Flags().String("subject-kind", "", "work_item, artifact, attempt, finding or plan")
	workEvalRequestCmd.Flags().String("rubric-ref", "", "Rubric reference")
	workEvalRequestCmd.MarkFlagRequired("scope")

	workEvalCompleteCmd.Flags().String("eval-id", "", "Eval ID; can be left out if only one is pending")
	workEvalCompleteCmd.Flags().String("subject", "", "ID of what is judged")
	workEvalCompleteCmd.Flags().String("subject-kind", "", "work_item, artifact, attempt, finding or plan")
	workEvalCompleteCmd.Flags().String("rubric-ref", "", "Rubric reference")
	workEvalCompleteCmd.Flags().String("verdict", "", "pass, fail or partial (required)")
	workEvalCompleteCmd.Flags().String("summary", "", "Summary")
	workEvalCompleteCmd.Flags().String("metrics", "", "Metrics inline JSON")
	workEvalCompleteCmd.Flags().String("metrics-file", "", "Metrics JSON file")
	workEvalCompleteCmd.MarkFlagRequired("verdict")

	workRetainCmd.Flags().String("subject", "", "ID of what is judged (required)")
	workRetainCmd.Flags().String("subject-kind", "", "work_item, artifact, attempt, finding or plan (required)")
	workRetainCmd.Flags().String("reason", "", "Retain reason")
	workRetainCmd.Flags().String("eval-ref", "", "Eval reference")
	workRetainCmd.MarkFlagRequired("subject")
	workRetainCmd.MarkFlagRequired("subject-kind")

	workDiscardCmd.Flags().String("subject", "", "ID of what is judged (required)")
	workDiscardCmd.Flags().String("subject-kind", "", "work_item, artifact, attempt, finding or plan (required)")
	workDiscardCmd.Flags().String("reason", "", "Discard reason")
	workDiscardCmd.MarkFlagRequired("subject")
	workDiscardCmd.MarkFlagRequired("subject-kind")

	takesText(workCompleteCmd, "summary")
	takesText(workFailCmd, "error")
	takesText(workCheckpointCmd, "summary")
	takesText(workBlockCmd, "reason")
	takesText(workObserveCmd, "summary")
	takesText(workFindingCmd, "statement")
	takesText(workReviewCmd, "scope")
}

// afterLease says how to go on from here: before is the item before the lease.
func afterLease(before *domain.WorkItem, who *domain.People) string {
	id := workItemDisplayID(before)
	next := fmt.Sprintf("Next: do it, then dits work complete %s \"what I did\"; on the way, dits work checkpoint %s \"half done\"\n", id, id)
	a := before.Interrupted()
	last := before.LastCheckpoint()
	if last != "" {
		last = "Last checkpoint: " + last + "\n"
	}
	switch {
	case a == nil:
		return next
	case a.ActorID == who.Me:
		return fmt.Sprintf("Your attempt was interrupted and goes on now; there is no need to start it again.\n%s%s", last, next)
	}
	return fmt.Sprintf("You take over from %s, who was interrupted. Look for what they left, such as a branch.\n%s%s", who.Show(a.ActorID), last, next)
}

// describe gives an item's title, its whole description and what else it holds.
func describe(wi *domain.WorkItem) string {
	text := fmt.Sprintf("\n%s: %s (%s, %s)\n", workItemDisplayID(wi), wi.Title, wi.Kind, wi.Priority)
	if strings.TrimSpace(wi.Body) != "" {
		text += indent(wi.Body) + "\n"
	}
	if more := moreAbout(wi, false); more != "" {
		text += fmt.Sprintf("More in dits work show %s: %s\n", workItemDisplayID(wi), more)
	}
	return text + "\n"
}
