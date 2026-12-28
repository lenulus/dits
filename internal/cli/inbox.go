package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/lenulus/dits/internal/domain"
	"github.com/spf13/cobra"
)

var workInboxCmd = &cobra.Command{
	Use:   "inbox",
	Short: "List what is waiting on you: handoffs, plans, reviews, evals and your own items",
	Long: "List what is waiting on you: handoffs to you, plans, reviews and evals that others want answered, " +
		"results of items you created or completed, work of yours that was interrupted, and unfinished items you " +
		"have leased or are assigned.",
	SuggestFor: []string{"mine", "pending", "waiting", "todo"},
	Args:       cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		w, _, err := openFresh(cmd)
		if err != nil {
			return err
		}
		defer w.Shutdown()
		q, err := w.Queue(context.Background())
		if err != nil {
			return err
		}
		who, err := w.People(context.Background())
		if err != nil {
			return err
		}
		asks := q.Asks(w.ActorID())
		if jsonOutput(cmd) {
			out := make([]map[string]any, len(asks))
			for i, a := range asks {
				out[i] = map[string]any{"id": workItemDisplayID(a.Item), "title": a.Item.Title, "kind": a.Kind}
				for k, v := range map[string]string{"ref": a.ID, "from": string(a.From), "text": a.Text, "body": a.Body} {
					if v != "" {
						out[i][k] = v
					}
				}
				if name := who.NameOf(a.From); name != "" {
					out[i]["from_name"] = name
				}
			}
			return printJSON(out)
		}
		if len(asks) == 0 {
			fmt.Println("Nothing is waiting on you. For new work: dits work lease --next, or choose from: dits work ready")
			return nil
		}
		for i, a := range asks {
			if i > 0 {
				fmt.Println()
			}
			printAsk(q, a, who)
		}
		return nil
	},
}

func printAsk(q *domain.Queue, a domain.Ask, who *domain.People) {
	id := workItemDisplayID(a.Item)
	fmt.Printf("%s %s\n", id, a.Item.Title)
	if a.From != "" {
		fmt.Printf("  %s from %s: %s\n", a.Kind, who.Show(a.From), a.Text)
	}
	if a.Body != "" && a.Body != a.Text {
		fmt.Println(indent(a.Body))
	}
	if n := len(a.Item.Artifacts); n > 0 && (a.Kind == "review" || a.Kind == "eval" || a.Kind == "result" || a.Kind == "handoff") {
		names := make([]string, n)
		for i, art := range a.Item.Artifacts {
			names[i] = art.Filename
		}
		fmt.Printf("  Files: %s (save one: dits work download %s %s)\n", strings.Join(names, ", "), id, names[0])
	}
	switch a.Kind {
	case "handoff":
		fmt.Printf("  Answer: dits work handoff-accept %s, or handoff-reject %s --reason \"...\"\n", id, id)
	case "plan":
		fmt.Printf("  Answer: dits work plan-accept %s, or plan-reject %s --reason \"...\"\n", id, id)
	case "review":
		fmt.Printf("  Answer: dits work review-complete %s --verdict approve|request_changes|reject --comment \"...\"\n", id)
	case "eval":
		fmt.Printf("  Answer: dits work eval-complete %s --eval-id %s --verdict pass|fail|partial --summary \"...\"\n", id, a.ID)
	case "result":
		fmt.Printf("  Answer: %s\n", closingAdvice(q, a.Item))
	case "interrupted":
		text := "You were interrupted while working on this"
		if a.Text != "" {
			text += ". Last checkpoint: " + a.Text
		}
		fmt.Printf("  %s\n  Carry on: dits work lease %s, then checkpoint or complete it\n", text, id)
	case "lease":
		fmt.Printf("  You hold the lease until %s\n", a.Item.LeaseExpiresAt.Format("2006-01-02 15:04:05"))
		fmt.Println("  Not you? Another agent in this folder is on it. Tell yourselves apart with: dits --as <name>")
	case "assignment":
		fmt.Println("  Assigned to you")
	}
}

func init() {
	offlineFlag(workInboxCmd)
	workCmd.AddCommand(workInboxCmd)
}

// closingAdvice says how a completed item gets closed under the project's
// rules, so that nobody waits for an approval that is not needed.
func closingAdvice(q *domain.Queue, wi *domain.WorkItem) string {
	id := workItemDisplayID(wi)
	if n := q.ApprovalsNeeded(wi); n > 0 {
		return fmt.Sprintf("needs %d more approval(s) by others before it can be closed: dits work review %s \"what to check\"", n, id)
	}
	return fmt.Sprintf("if the result is right, close it: dits work close %s (no approval needed). If not: dits work reopen %s", id, id)
}
