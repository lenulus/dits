package cli

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

func jsonOutput(cmd *cobra.Command) bool {
	v, _ := cmd.Flags().GetBool("json")
	return v
}

func printJSON(v any) error {
	data, err := workops.EncodeJSON(v)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, data, "", "  "); err != nil {
		return err
	}
	fmt.Println(out.String())
	return nil
}

// report prints the result of a change to an item: a sentence or, with --json,
// an object with the item's ID and the given fields, such as IDs that later
// commands need.
func report(cmd *cobra.Command, wi *domain.WorkItem, fields map[string]any, format string, args ...any) error {
	if !jsonOutput(cmd) {
		fmt.Printf(format, args...)
		return nil
	}
	out := map[string]any{"id": workItemDisplayID(wi)}
	for k, v := range fields {
		out[k] = v
	}
	return printJSON(out)
}
