package cli

import (
	"context"
	"fmt"

	"github.com/lenulus/pf/internal/domain"
	"github.com/spf13/cobra"
)

var workInboxCmd = &cobra.Command{
	Use:   "inbox",
	Short: "List what is waiting on you: handoffs, plans, reviews and your own items",
	Long: "List what is waiting on you: handoffs to you, plans and reviews that others want answered, and unfinished items you " +
		"have leased or are assigned. Run dits sync first to get what others sent.",
	SuggestFor: []string{"mine", "pending", "waiting", "todo"},
	Args:       cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		q, err := w.Queue(context.Background())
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
			}
			return printJSON(out)
		}
		if len(asks) == 0 {
			fmt.Println("Nothing is waiting on you. For new work: dits work ready")
			return nil
		}
		for i, a := range asks {
			if i > 0 {
				fmt.Println()
			}
			printAsk(a, w.ActorID())
		}
		return nil
	},
}

func printAsk(a domain.Ask, me domain.ActorID) {
	id := workItemDisplayID(a.Item)
	fmt.Printf("%s %s\n", id, a.Item.Title)
	if a.From != "" {
		fmt.Printf("  %s from %s: %s\n", a.Kind, actorName(a.From, me), a.Text)
	}
	if a.Body != "" && a.Body != a.Text {
		fmt.Println(indent(a.Body))
	}
	switch a.Kind {
	case "handoff":
		fmt.Printf("  Answer: dits work handoff-accept %s, or handoff-reject %s --reason \"...\"\n", id, id)
	case "plan":
		fmt.Printf("  Answer: dits work plan-accept %s, or plan-reject %s --reason \"...\"\n", id, id)
	case "review":
		fmt.Printf("  Answer: dits work review-complete %s --verdict approve|request_changes|reject --comment \"...\"\n", id)
	case "lease":
		fmt.Printf("  You hold the lease until %s\n", a.Item.LeaseExpiresAt.Format("2006-01-02 15:04:05"))
	case "assignment":
		fmt.Println("  Assigned to you")
	}
}

func init() {
	workCmd.AddCommand(workInboxCmd)
}
