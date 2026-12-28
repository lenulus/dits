package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

var identityCmd = &cobra.Command{
	Use:   "identity",
	Short: "Manage identity",
}

var identityShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show current identity",
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		if proj.Identity == nil {
			return errors.New("no identity configured; re-run 'dits init' to generate one")
		}

		if jsonOutput(cmd) {
			return printJSON(map[string]any{
				"actor_id": proj.Identity.ActorID, "public_key": proj.Identity.PublicKey, "node_id": proj.Config.NodeID,
			})
		}
		fmt.Printf("Actor ID:    %s\n", proj.Identity.ActorID)
		fmt.Printf("Public Key:  %s\n", proj.Identity.PublicKey)
		fmt.Printf("Node ID:     %s\n", proj.Config.NodeID)
		return nil
	},
}

func init() {
	identityShowCmd.Flags().Bool("json", false, "Print the result as JSON")
	identityCmd.AddCommand(identityShowCmd)
}
