package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

var identityCmd = &cobra.Command{
	Use:   "identity",
	Short: "Your identity and name, and others' names",
}

var identityShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show who you are here",
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		proj := w.Proj

		if proj.Identity == nil {
			return errors.New("no identity configured; re-run 'dits init' to generate one")
		}

		who, err := w.People(cmd.Context())
		if err != nil {
			return err
		}
		name := who.NameOf(who.Me)
		if jsonOutput(cmd) {
			return printJSON(map[string]any{
				"name": name, "actor_id": proj.Identity.ActorID, "public_key": proj.Identity.PublicKey, "node_id": proj.Config.NodeID,
			})
		}
		if name == "" {
			name = "none; choose one with: dits identity name <name>"
		}
		fmt.Printf("Name:        %s\n", name)
		fmt.Printf("Actor ID:    %s\n", proj.Identity.ActorID)
		fmt.Printf("Public Key:  %s\n", proj.Identity.PublicKey)
		fmt.Printf("Node ID:     %s\n", proj.Config.NodeID)
		return nil
	},
}

var identityNameCmd = &cobra.Command{
	Use:   "name <name>",
	Short: "Choose the name others can use for you",
	Long:  "Choose the name others can use for you instead of your actor ID. They get it when you and they have synced. Run it again to change your name.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		if err := w.SetName(cmd.Context(), args[0]); err != nil {
			return err
		}
		if jsonOutput(cmd) {
			return printJSON(map[string]any{"name": args[0], "actor_id": w.ActorID()})
		}
		fmt.Printf("You are now called %s. Others see it after: dits sync\n", args[0])
		return nil
	},
}

var identityListCmd = &cobra.Command{
	Use:        "list",
	Short:      "List everyone who has a name, with their actor IDs",
	SuggestFor: []string{"people", "actors", "who"},
	Args:       cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		w, err := openWorkOps()
		if err != nil {
			return err
		}
		defer w.Shutdown()
		who, err := w.People(cmd.Context())
		if err != nil {
			return err
		}
		if jsonOutput(cmd) {
			out := make([]map[string]any, len(who.Names))
			for i, n := range who.Names {
				out[i] = map[string]any{"name": n.Name, "actor_id": n.ActorID}
			}
			return printJSON(out)
		}
		if len(who.Names) == 0 {
			fmt.Println("Nobody has a name yet. Choose yours with: dits identity name <name>")
			return nil
		}
		for _, n := range who.Names {
			you := ""
			if n.ActorID == who.Me {
				you = "  (you)"
			}
			fmt.Printf("%-20s %s%s\n", n.Name, n.ActorID, you)
		}
		return nil
	},
}

func init() {
	for _, c := range []*cobra.Command{identityShowCmd, identityNameCmd, identityListCmd} {
		c.Flags().Bool("json", false, "Print the result as JSON")
		identityCmd.AddCommand(c)
	}
}
