package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/store"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

var workCmd = &cobra.Command{
	Use:   "work",
	Short: "Find, do, record and plan work: start here",
	Long: `Manage work items. IDs are short, such as ACME-1. Add --json for output to parse.

To work on an item:
  dits work inbox                          what is waiting on you
  dits work lease --next --wait            claim the most important item that is free, and see it;
                                           if none is, wait up to 100s for one
  dits work ready                          or choose: what you can pick up, most important first
  dits work lease ACME-1                   and claim it (see: dits work lease --help)
  dits work checkpoint ACME-1 "half done"  record progress and renew the lease
  dits work complete ACME-1 "what I did"   finish and close it; or: dits work fail ACME-1 "why"
  dits sync                                send new items and comments, if there is a server; the commands above sync by themselves

In scripts: ready and lease --next end with exit status 3 if nothing is free yet, and 4 if all work is finished.`,
}

// --- Helpers ---

func openWorkOps() (*workops.WorkOps, error) {
	w, err := workops.Open(workops.Options{Agent: flagAgent, Model: flagModel})
	if err != nil {
		return nil, err
	}
	w.SetLogger(cliLogger)
	w.OnNotice = func(msg string) { fmt.Fprintln(os.Stderr, "Note: "+msg) }
	w.OnWait = func(d time.Duration) { w.OnNotice(fmt.Sprintf("Nothing is free yet; waiting for up to %s.", d)) }
	return w, nil
}

// openFresh is openWorkOps for commands that show things: it gets the latest
// from the server first, unless the user does not want that. If the server
// does not answer, stale is true.
func openFresh(cmd *cobra.Command) (w *workops.WorkOps, stale bool, err error) {
	if w, err = openWorkOps(); err != nil {
		return nil, false, err
	}
	if offline, _ := cmd.Flags().GetBool("offline"); !offline {
		stale = !w.Refresh(cmd.Context())
	}
	return w, stale, nil
}

// noWork is the exit status for a list of items without any to do.
func noWork(q *domain.Queue, items []domain.WorkItem, stale bool) error {
	for i := range items {
		if !q.IsDone(&items[i]) {
			return exitStatus(exitNoneReady)
		}
	}
	if stale { // there may be new work: do not send anyone home
		return exitStatus(exitNoneReady)
	}
	return exitStatus(exitAllDone)
}

func offlineFlag(cmds ...*cobra.Command) {
	for _, c := range cmds {
		c.Flags().Bool("offline", false, "Show what is known here, without asking the server")
	}
}

func workItemDisplayID(wi *domain.WorkItem) string { return workops.DisplayID(wi) }

func resolveWI(ctx context.Context, w *workops.WorkOps, ref string) (*domain.WorkItem, error) {
	return w.ResolveWorkItem(ctx, ref)
}

// --- Commands ---

var workCreateCmd = &cobra.Command{
	Use:        "create [title]",
	SuggestFor: []string{"new", "add", "open"},
	Short:      "Create a work item, with its priority, parent and dependencies",
	Example: `  dits work create "Fix login" --kind issue --priority high --body "Fails on Safari"
  dits work create "Test the fix" --parent ACME-1 --depends-on ACME-2`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		title, _ := cmd.Flags().GetString("title")
		body, _ := cmd.Flags().GetString("body")
		labels, _ := cmd.Flags().GetStringSlice("label")
		kind, _ := cmd.Flags().GetString("kind")

		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()

		priority, _ := cmd.Flags().GetString("priority")
		parent, _ := cmd.Flags().GetString("parent")
		dependsOn, _ := cmd.Flags().GetStringSlice("depends-on")
		res, err := w.Create(context.Background(), workops.CreateInput{
			Kind: kind, Title: title, Body: body, Labels: labels, Priority: priority, Parent: parent, DependsOn: dependsOn,
		})
		if err != nil {
			return err
		}
		return report(cmd, res.WorkItem, map[string]any{"kind": res.WorkItem.Kind, "title": res.WorkItem.Title, "status": res.WorkItem.Status, "priority": res.WorkItem.Priority}, "Created %s: %s [%s]\n", res.SharedID, res.WorkItem.Title, res.WorkItem.Kind)
	},
}

// noneOpen says that no item is open, so that an agent knows it need not wait.
// If that is stale, others may have added work since.
func noneOpen(q *domain.Queue, stale bool) string {
	if stale {
		return "No open work is known here, but there may be some: the server could not be reached. Try again later."
	}
	if n := len(q.Items()); n > 0 {
		return fmt.Sprintf("No open work: every item is finished (%d in all). See them with: dits work list --all", n)
	}
	return "No work items yet. Add one with: dits work create <title>"
}

var workListCmd = &cobra.Command{
	Use:     "list",
	Short:   "List work items",
	Long:    "List the work items that are not closed, and who has them or what they wait for.\n\nThe exit status is 4 if all work is finished, unless you ask for closed items or for a status.",
	Aliases: []string{"ls"},
	RunE: func(cmd *cobra.Command, args []string) error {
		w, stale, err := openFresh(cmd)
		if err != nil {
			return err
		}
		defer w.Shutdown()

		status, _ := cmd.Flags().GetString("status")
		kind, _ := cmd.Flags().GetString("kind")
		all, _ := cmd.Flags().GetBool("all")

		filter := store.WorkItemFilter{}
		if status != "" {
			filter.Status = status
		}
		if kind != "" {
			filter.Kind = kind
		}

		ctx := context.Background()
		q, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		items, err := w.ListWorkItems(ctx, filter, all)
		if err != nil {
			return err
		}
		empty := "No work items found."
		if status == "" && kind == "" && !all {
			empty = noneOpen(q, stale)
		}
		if err := printItems(cmd, w, q, items, empty); err != nil {
			return err
		}
		if status == "" && !all && !slices.ContainsFunc(items, func(wi domain.WorkItem) bool { return !q.IsDone(&wi) }) {
			return noWork(q, items, stale)
		}
		return nil
	},
}

var workReadyCmd = &cobra.Command{
	Use:   "ready",
	Short: "List the items you can pick up now, most important first",
	Long: "List the items you can pick up now, in the order to do them: highest priority first, then those that hold up others, then oldest. An item counts as urgent as the most urgent one it holds up. Left out are items that are blocked, leased, " +
		"already completed or failed for good, and items waiting for others: those they depend on or, for a parent, its children.\n\nEach item comes with its description and what else is known about it, so you can choose and start without opening them all.\n\nThe exit status is 0 if something is ready, 3 if nothing is ready yet, and 4 if there is no unfinished work, so nothing to wait for.",
	SuggestFor: []string{"next", "available", "todo"},
	Args:       cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		kind, _ := cmd.Flags().GetString("kind")
		limit, _ := cmd.Flags().GetInt("limit")
		w, stale, err := openFresh(cmd)
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		q, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		items, err := w.ListWorkItems(ctx, store.WorkItemFilter{Kind: kind}, false)
		if err != nil {
			return err
		}
		// Some workflows end otherwise than by closing.
		items = slices.DeleteFunc(items, func(wi domain.WorkItem) bool { return q.IsDone(&wi) })
		ready := q.Ready(items)
		found := len(ready)
		if !cmd.Flags().Changed("limit") && !jsonOutput(cmd) {
			limit = 10 // enough to choose from; a program gets all, as it sees no note
		}
		if limit > 0 && limit < found {
			ready = ready[:limit]
		}
		empty := "Nothing is ready, but there is unfinished work. Wait for an item with: dits work lease --next --wait. See what is in the way with: dits work list"
		if len(items) == 0 {
			empty = "Nothing is ready."
			if kind == "" {
				empty = noneOpen(q, stale)
			}
		}
		if jsonOutput(cmd) || found == 0 {
			if err := printItems(cmd, w, q, ready, empty); err != nil {
				return err
			}
			if found == 0 {
				return noWork(q, items, stale)
			}
			return nil
		}
		return printReady(ctx, w, q, items, ready, found)
	},
}

var workPriorityCmd = &cobra.Command{
	Use:        "priority <id> <priority>",
	Short:      "Change how urgent an item is: low, medium, high or critical",
	SuggestFor: []string{"prioritize", "urgent"},
	Args:       cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.SetPriority(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"priority": args[1]}, "Priority of %s: %s\n", workItemDisplayID(wi), args[1])
	},
}

// printItems prints items as a table or as JSON.
func printItems(cmd *cobra.Command, w *workops.WorkOps, q *domain.Queue, items []domain.WorkItem, none string) error {
	if jsonOutput(cmd) {
		return printJSON(workops.ItemViews(q, items))
	}
	if len(items) == 0 {
		fmt.Println(none)
		return nil
	}
	who, err := w.People(context.Background())
	if err != nil {
		return err
	}
	for i := range items {
		wi := &items[i]
		note := workops.StateNote(q, wi, who)
		if note != "" {
			note = "  (" + note + ")"
		}
		printItem(wi, note)
	}
	return nil
}

func printItem(wi *domain.WorkItem, note string) {
	fmt.Printf("%-10s %-13s %-11s %-8s  %s%s\n", workItemDisplayID(wi), wi.Kind, wi.Status, wi.Priority, wi.Title, note)
}

var workShowCmd = &cobra.Command{
	Use:        "show <id>",
	SuggestFor: []string{"get", "view", "info"},
	Short:      "Show work item details",
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()

		ctx := context.Background()
		find := w.RefreshItem
		if offline, _ := cmd.Flags().GetBool("offline"); offline {
			find = w.ResolveWorkItem
		}
		wi, err := find(ctx, args[0])
		if err != nil {
			return err
		}

		q, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return printJSON(workops.ItemView{Item: *wi, Queue: q})
		}

		who, err := w.People(ctx)
		if err != nil {
			return err
		}
		id := workItemDisplayID(wi)
		fmt.Printf("Work Item: %s\n", id)
		fmt.Printf("ID:        %s\n", wi.ID)
		fmt.Printf("Kind:      %s\n", wi.Kind)
		fmt.Printf("Title:     %s\n", wi.Title)
		fmt.Printf("Status:    %s\n", wi.Status)
		fmt.Printf("Priority:  %s\n", wi.Priority)
		fmt.Printf("Created:   %s by %s\n", wi.CreatedAt.Format(time.RFC3339), who.Show(wi.CreatedBy))
		fmt.Printf("Updated:   %s\n", wi.UpdatedAt.Format(time.RFC3339))

		if wi.Blocked {
			fmt.Printf("Blocked:   %s\n", wi.BlockedReason)
		}
		if waiting := waitingRefs(q, wi.ID); len(waiting) > 0 {
			fmt.Printf("Waits for: %s\n", strings.Join(waiting, ", "))
		}
		if wi.LeaseHolder != nil {
			fmt.Printf("Leased by: %s (expires %s)\n", who.Show(*wi.LeaseHolder), wi.LeaseExpiresAt.Format(time.RFC3339))
		}
		if wi.CurrentAttempt != nil {
			fmt.Printf("Attempt:   %s\n", *wi.CurrentAttempt)
		}
		if a := wi.Interrupted(); a != nil {
			fmt.Printf("Interrupted: the lease of %s ended during this attempt. To carry on: dits work lease %s\n", who.Show(a.ActorID), id)
		}
		if wi.CompletedAttempt != nil && !q.IsDone(wi) {
			fmt.Printf("Completed: %s (not closed yet; dits work reopen %s to have it redone)\n", *wi.CompletedAttempt, id)
		}
		if wi.FailedAttempt != nil {
			fmt.Printf("Failed:    %s, not retryable (not in the ready queue until reopened)\n", *wi.FailedAttempt)
		}
		if wi.RetainedOutcomeRef != nil {
			fmt.Printf("Retained:  %s\n", *wi.RetainedOutcomeRef)
		}

		if len(wi.Labels) > 0 {
			fmt.Printf("Labels:    %s\n", strings.Join(wi.Labels, ", "))
		}
		if len(wi.Assignees) > 0 {
			assignees := make([]string, len(wi.Assignees))
			for i, a := range wi.Assignees {
				assignees[i] = who.Show(a)
			}
			fmt.Printf("Assigned:  %s\n", strings.Join(assignees, ", "))
		}
		if lines := workops.RelationLines(q, wi); len(lines) > 0 {
			fmt.Printf("\nRelations:\n  %s\n", strings.Join(lines, "\n  "))
		}
		if wi.Body != "" {
			fmt.Printf("\n%s\n", wi.Body)
		}

		if len(wi.Artifacts) > 0 {
			fmt.Printf("\n--- Artifacts (%d), get one with: dits work download %s <file or ID> ---\n", len(wi.Artifacts), id)
			for _, a := range wi.Artifacts {
				t := a.ArtifactType
				if t == "" {
					t = "-"
				}
				if a.SemanticRole != "" {
					t += ", " + a.SemanticRole
				}
				fmt.Printf("  %s  %-8s  %s  (%d bytes)  %s%s\n", a.ID, t, a.Filename, a.SizeBytes, a.ContentHash, origin(a.ProducedBy))
			}
		}
		if len(wi.Attempts) > 0 {
			fmt.Printf("\n--- Attempts (%d) ---\n", len(wi.Attempts))
			for _, a := range wi.Attempts {
				completed := ""
				if a.CompletedAt != nil {
					completed = fmt.Sprintf(" -> %s", a.CompletedAt.Format(time.RFC3339))
				}
				fmt.Printf("  #%d %s  %-10s  %s%s\n", a.Number, a.AttemptID, a.Status, a.StartedAt.Format(time.RFC3339), completed)
				if a.Summary != "" {
					fmt.Println(indent(a.Summary))
				}
			}
		}
		if len(wi.Checkpoints) > 0 {
			fmt.Printf("\n--- Checkpoints (%d) ---\n", len(wi.Checkpoints))
			for _, cp := range wi.Checkpoints {
				fmt.Printf("  %s%s (%s)\n", percent(cp.Progress), cp.Summary, cp.Timestamp.Format(time.RFC3339))
			}
		}
		if len(wi.Observations) > 0 {
			fmt.Printf("\n--- Observations (%d) ---\n", len(wi.Observations))
			for _, obs := range wi.Observations {
				fmt.Printf("  [%s] %s%s\n", obs.Timestamp.Format(time.RFC3339), obs.Summary, origin(obs.ProducedBy))
			}
		}
		if len(wi.Findings) > 0 {
			fmt.Printf("\n--- Findings (%d) ---\n", len(wi.Findings))
			for _, f := range wi.Findings {
				retracted := ""
				if f.Retracted {
					retracted = " [RETRACTED]"
				}
				fmt.Printf("  [%.0f%%] %s%s%s  %s\n", f.Confidence*100, f.Statement, retracted, origin(f.ProducedBy), f.EventID)
				for _, ref := range f.EvidenceRefs {
					for _, a := range wi.Artifacts {
						if a.ContentHash == ref {
							ref = a.Filename
						}
					}
					fmt.Printf("      Evidence: %s\n", ref)
				}
			}
		}
		if len(wi.Outcomes) > 0 || wi.RetainedOutcomeRef != nil {
			fmt.Printf("\n--- Outcomes ---\n")
			if wi.RetainedOutcomeRef != nil {
				fmt.Printf("  Retained: %s\n", *wi.RetainedOutcomeRef)
			}
			for _, oc := range wi.Outcomes {
				evalInfo := ""
				if oc.EvalRef != "" {
					evalInfo = fmt.Sprintf(" (eval: %s)", oc.EvalRef)
				}
				fmt.Printf("  [%s] %s %s %s%s\n", oc.Decision, oc.SubjectKind, oc.SubjectRef, oc.Reason, evalInfo)
			}
		}
		printDecisions(wi, who)
		if len(wi.Comments) > 0 {
			fmt.Printf("\n--- Comments (%d) ---\n", len(wi.Comments))
			for _, c := range wi.Comments {
				fmt.Printf("\n[%s] %s%s:\n%s\n", c.Timestamp.Format(time.RFC3339), who.Show(c.ActorID), origin(c.ProducedBy), c.Body)
			}
		}

		privateLabels, _ := w.Proj.DB.GetPrivateLabels(ctx, wi.ID)
		annotations, _ := w.Proj.DB.GetAnnotations(ctx, wi.ID)
		if len(privateLabels) > 0 || len(annotations) > 0 {
			fmt.Printf("\n--- Local (not synced) ---\n")
			if len(privateLabels) > 0 {
				fmt.Printf("Private labels: %s\n", strings.Join(privateLabels, ", "))
			}
			if len(annotations) > 0 {
				fmt.Println("Annotations:")
				for k, v := range annotations {
					fmt.Printf("  %-20s %s\n", k, v)
				}
			}
		}
		return nil
	},
}

var workCommentCmd = &cobra.Command{
	Use:        "comment <id>",
	Short:      "Add a comment",
	SuggestFor: []string{"note"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		body, _ := cmd.Flags().GetString("body")
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.Comment(ctx, wi.ID, body); err != nil {
			return err
		}
		return report(cmd, wi, nil, "Commented on %s\n", workItemDisplayID(wi))
	},
}

var workCloseCmd = &cobra.Command{
	Use:   "close <id>",
	Short: "Close an item without an attempt, or after approval",
	Long:  "Close an item that is done, so that items waiting for it can start. If you started an attempt, complete closes the item too. Refused if the project requires approvals for its kind and they are missing.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if wi.Status == "closed" {
			return report(cmd, wi, map[string]any{"status": wi.Status, "changed": false}, "Already closed.\n")
		}
		before, err := w.Queue(ctx)
		if err != nil {
			return err
		}
		updated, err := w.Close(ctx, wi.ID)
		if err != nil {
			return err
		}
		freed, err := readyAfter(ctx, w, before)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"status": updated.Status, "now_ready": freed}, "Closed %s\n%s", workItemDisplayID(wi), nowReady(freed))
	},
}

var workReopenCmd = &cobra.Command{
	Use:   "reopen <id>",
	Short: "Put a closed, completed or failed item back in the ready queue",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if wi.Status != "closed" && wi.CompletedAttempt == nil && wi.FailedAttempt == nil {
			return report(cmd, wi, map[string]any{"status": wi.Status, "changed": false}, "Not closed, completed or failed.\n")
		}
		updated, err := w.Reopen(ctx, wi.ID)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"status": updated.Status}, "Reopened %s\n", workItemDisplayID(wi))
	},
}

var workStatusCmd = &cobra.Command{
	Use:        "status <id> <status>",
	Short:      "Move an item to another status its workflow allows",
	SuggestFor: []string{"update", "set-status", "move", "transition"},
	Args:       cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.SetStatus(ctx, wi.ID, wi.Status, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"status": args[1], "previous_status": wi.Status}, "Status: %s -> %s on %s\n", wi.Status, args[1], workItemDisplayID(wi))
	},
}

var workLabelAddCmd = &cobra.Command{
	Use:   "label-add <id> <slug>",
	Short: "Add a label (see: dits meta label list)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.AddLabel(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"label": args[1]}, "Added label %q to %s\n", args[1], workItemDisplayID(wi))
	},
}

var workLabelRemoveCmd = &cobra.Command{
	Use:   "label-remove <id> <slug>",
	Short: "Remove a label",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.RemoveLabel(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"label": args[1]}, "Removed label %q from %s\n", args[1], workItemDisplayID(wi))
	},
}

var workAssignCmd = &cobra.Command{
	Use:   "assign <id> <name or actor ID>",
	Short: "Assign an item to an actor (does not lease it)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		actor, err := w.FindActor(ctx, args[1])
		if err != nil {
			return err
		}
		if _, err := w.Assign(ctx, wi.ID, actor); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"actor": actor}, "Assigned %s to %s\n", workItemDisplayID(wi), args[1])
	},
}

var workUnassignCmd = &cobra.Command{
	Use:   "unassign <id> <name or actor ID>",
	Short: "Remove an assignee",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		actor := domain.ActorID(args[1])
		if !slices.Contains(wi.Assignees, actor) { // older items may name anything
			if actor, err = w.FindActor(ctx, args[1]); err != nil {
				return err
			}
		}
		if _, err := w.Unassign(ctx, wi.ID, actor); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"actor": actor}, "Unassigned %s from %s\n", args[1], workItemDisplayID(wi))
	},
}

var workLinkCmd = &cobra.Command{
	Use:   "link <id> <type> <target-id>",
	Short: "Relate an item to another, e.g. link ACME-1 depends_on ACME-2",
	Long: `Relate an item to another. The usual types are depends_on, blocks, blocked_by, child_of, parent_of, relates_to,
duplicates, derived_from and supersedes.

An item is not ready while one it depends on, or is blocked by, is unfinished. A parent waits for its children.
Both items show the relation, so record it once.`,
	Args: cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		target, err := resolveWI(ctx, w, args[2])
		if err != nil {
			return fmt.Errorf("target: %w", err)
		}
		if _, err := w.Link(ctx, wi.ID, args[1], target.ID); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"relation": args[1], "target": workItemDisplayID(target)}, "%s %s %s\n", workItemDisplayID(wi), args[1], workItemDisplayID(target))
	},
}

var workUnlinkCmd = &cobra.Command{
	Use:   "unlink <id> <type> <target-id>",
	Short: "Remove a relation",
	Args:  cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		target, err := resolveWI(ctx, w, args[2])
		if err != nil {
			return fmt.Errorf("target: %w", err)
		}
		if _, err := w.Unlink(ctx, wi.ID, args[1], target.ID); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"relation": args[1], "target": workItemDisplayID(target)}, "Unlinked %s %s %s\n", workItemDisplayID(wi), args[1], workItemDisplayID(target))
	},
}

var workAttachCmd = &cobra.Command{
	Use:   "attach <id> <file>",
	Short: "Attach a file",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		var o workops.AttachOptions
		o.Type, _ = cmd.Flags().GetString("type")
		o.Role, _ = cmd.Flags().GetString("role")
		o.Tool, _ = cmd.Flags().GetString("tool")
		res, err := w.Attach(ctx, wi.ID, args[1], o)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"artifact_id": res.ArtifactID, "filename": res.Filename, "size_bytes": res.SizeBytes}, "Attached %s to %s (%s, %d bytes)\n", res.Filename, workItemDisplayID(wi), res.ArtifactID, res.SizeBytes)
	},
}

var workDetachCmd = &cobra.Command{
	Use:   "detach <id> <artifact-id>",
	Short: "Remove an attached file",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		if _, err := w.Detach(ctx, wi.ID, domain.ArtifactID(args[1])); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"artifact_id": args[1]}, "Detached %s from %s\n", args[1], workItemDisplayID(wi))
	},
}

func init() {
	workCmd.PersistentFlags().Bool("json", false, "Print the result as JSON")

	workCmd.AddCommand(workCreateCmd)
	workCmd.AddCommand(workListCmd)
	workCmd.AddCommand(workReadyCmd)
	workCmd.AddCommand(workPriorityCmd)
	workCmd.AddCommand(workShowCmd)
	workCmd.AddCommand(workCommentCmd)
	workCmd.AddCommand(workCloseCmd)
	workCmd.AddCommand(workReopenCmd)
	workCmd.AddCommand(workStatusCmd)
	workCmd.AddCommand(workLabelAddCmd)
	workCmd.AddCommand(workLabelRemoveCmd)
	workCmd.AddCommand(workAssignCmd)
	workCmd.AddCommand(workUnassignCmd)
	workCmd.AddCommand(workLinkCmd)
	workCmd.AddCommand(workUnlinkCmd)
	workCmd.AddCommand(workAttachCmd)
	workCmd.AddCommand(workDetachCmd)

	workCreateCmd.Flags().StringP("title", "t", "", "Title (required)")
	workCreateCmd.Flags().StringP("body", "b", "", "Body/description")
	workCreateCmd.Flags().StringSliceP("label", "l", nil, "Labels")
	workCreateCmd.Flags().StringP("kind", "k", "task", "task, issue, investigation, plan, decision, execution, handoff or eval, unless the project defines others")
	workCreateCmd.Flags().StringP("priority", "p", "", "low, medium, high or critical (default medium)")
	workCreateCmd.Flags().String("parent", "", "ID of the item this is part of")
	workCreateCmd.Flags().StringSlice("depends-on", nil, "IDs of items that must be done first")
	workCreateCmd.MarkFlagRequired("title")
	textArg(workCreateCmd, "title", 0)

	offlineFlag(workReadyCmd, workListCmd, workShowCmd)
	workReadyCmd.Flags().StringP("kind", "k", "", "Filter by kind")
	workReadyCmd.Flags().IntP("limit", "n", 0, "List at most this many; 0 lists all (default 10, or all with --json)")

	workListCmd.Flags().StringP("status", "s", "", "Filter by status")
	workListCmd.Flags().StringP("kind", "k", "", "Filter by kind")
	workListCmd.Flags().BoolP("all", "a", false, "Include closed")

	workAttachCmd.Flags().String("type", "", "What it is: log, patch, screenshot, report, json_output, trace, plan or model_response, unless the project defines others")
	workAttachCmd.Flags().String("role", "", "What it is for: "+strings.Join(domain.SemanticRoles, ", "))
	workAttachCmd.Flags().String("tool", "", "Tool that made it")

	workCommentCmd.Flags().StringP("body", "b", "", "Comment body (required)")
	workCommentCmd.MarkFlagRequired("body")
	takesText(workCommentCmd, "body")
}

var workDownloadCmd = &cobra.Command{
	Use:   "download <id> [file or artifact ID]",
	Short: "Save a file attached to an item",
	Long: "Save a file attached to an item in the current directory, or where --output says. " +
		"The file can be left out if the item has only one. Existing files are not overwritten.",
	SuggestFor: []string{"get-artifact", "fetch", "artifact"},
	Args:       cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		dest, _ := cmd.Flags().GetString("output")
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		ctx := context.Background()
		wi, err := resolveWI(ctx, w, args[0])
		if err != nil {
			return err
		}
		ref := ""
		if len(args) > 1 {
			ref = args[1]
		}
		path, err := w.Download(ctx, wi.ID, ref, dest)
		if err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"path": path}, "Saved %s\n", path)
	},
}

func init() {
	workDownloadCmd.Flags().StringP("output", "o", "", "File or directory to save to (default: the current directory)")
	workCmd.AddCommand(workDownloadCmd)
}

// origin says which model or tool made something, if that is known.
func origin(p *domain.ProducedBy) string {
	if p == nil {
		return ""
	}
	var by []string
	for _, s := range []string{p.Model, p.Tool} {
		if s != "" {
			by = append(by, s)
		}
	}
	if len(by) == 0 {
		return ""
	}
	return " (made with " + strings.Join(by, ", ") + ")"
}
