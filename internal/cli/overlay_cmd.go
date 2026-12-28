package cli

import (
	"context"
	"fmt"
	"sort"

	"github.com/spf13/cobra"
)

// --- Annotations (key-value notes on work items, local only) ---

var issueAnnotateCmd = &cobra.Command{
	Use:   "annotate <issue-id> <key> <value>",
	Short: "Set a local annotation on an issue (not synced)",
	Args:  cobra.ExactArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		ctx := context.Background()
		wi, err := resolveWorkItem(ctx, proj, args[0])
		if err != nil {
			return err
		}

		if err := proj.DB.SetAnnotation(ctx, wi.ID, args[1], args[2]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"key": args[1], "value": args[2]}, "Set annotation %s=%s on %s (local only)\n", args[1], args[2], workItemDisplayID(wi))
	},
}

var issueAnnotationsCmd = &cobra.Command{
	Use:   "annotations <issue-id>",
	Short: "Show local annotations for an issue",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		ctx := context.Background()
		wi, err := resolveWorkItem(ctx, proj, args[0])
		if err != nil {
			return err
		}

		annotations, err := proj.DB.GetAnnotations(ctx, wi.ID)
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			if annotations == nil {
				annotations = map[string]string{}
			}
			return printJSON(annotations)
		}
		if len(annotations) == 0 {
			fmt.Println("No annotations.")
			return nil
		}

		keys := make([]string, 0, len(annotations))
		for k := range annotations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-20s %s\n", k, annotations[k])
		}
		return nil
	},
}

var issueAnnotateDeleteCmd = &cobra.Command{
	Use:   "annotate-delete <issue-id> <key>",
	Short: "Delete a local annotation",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		ctx := context.Background()
		wi, err := resolveWorkItem(ctx, proj, args[0])
		if err != nil {
			return err
		}

		if err := proj.DB.DeleteAnnotation(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"key": args[1]}, "Deleted annotation %q on %s\n", args[1], workItemDisplayID(wi))
	},
}

// --- Private labels (local only, not synced) ---

var issuePrivateLabelAddCmd = &cobra.Command{
	Use:   "private-label-add <issue-id> <label>",
	Short: "Add a private label to an issue (not synced)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		ctx := context.Background()
		wi, err := resolveWorkItem(ctx, proj, args[0])
		if err != nil {
			return err
		}

		if err := proj.DB.AddPrivateLabel(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"label": args[1]}, "Added private label %q to %s (local only)\n", args[1], workItemDisplayID(wi))
	},
}

var issuePrivateLabelRemoveCmd = &cobra.Command{
	Use:   "private-label-remove <issue-id> <label>",
	Short: "Remove a private label from an issue",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		ctx := context.Background()
		wi, err := resolveWorkItem(ctx, proj, args[0])
		if err != nil {
			return err
		}

		if err := proj.DB.RemovePrivateLabel(ctx, wi.ID, args[1]); err != nil {
			return err
		}
		return report(cmd, wi, map[string]any{"label": args[1]}, "Removed private label %q from %s\n", args[1], workItemDisplayID(wi))
	},
}

func init() {
	workCmd.AddCommand(issueAnnotateCmd)
	workCmd.AddCommand(issueAnnotationsCmd)
	workCmd.AddCommand(issueAnnotateDeleteCmd)
	workCmd.AddCommand(issuePrivateLabelAddCmd)
	workCmd.AddCommand(issuePrivateLabelRemoveCmd)
}
