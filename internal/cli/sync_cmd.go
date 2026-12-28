package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

var syncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Send your changes to the server and get everyone else's",
	Long:  "Send your changes to the server and get everyone else's. Until you sync, others do not see what you did.",
	RunE: func(cmd *cobra.Command, args []string) error {
		serverURL, _ := cmd.Flags().GetString("server")

		w, err := workops.Open(workops.Options{Agent: flagAgent, Model: flagModel})
		if err != nil {
			return err
		}
		w.SetLogger(cliLogger)
		w.AcceptForged, _ = cmd.Flags().GetBool("accept-bad-signatures")
		defer w.Shutdown()

		if serverURL == "" && w.Proj.Config.ServerURL == "" {
			return errors.New("this project has no server, so your work is only on this machine; add one with: dits remote set <url>")
		}
		if !jsonOutput(cmd) {
			fmt.Printf("Syncing with %s...\n", firstNonEmpty(serverURL, w.Proj.Config.ServerURL))
		}

		res, err := w.Sync(context.Background(), serverURL)
		if err != nil {
			return err
		}

		q, err := w.Queue(context.Background())
		if err != nil {
			return err
		}
		received := []string{}
		for _, id := range res.Received {
			if wi := q.Item(id); wi != nil {
				received = append(received, itemRef(wi))
			}
		}
		waiting := len(q.Asks(w.ActorID()))

		if jsonOutput(cmd) {
			renumbered := []map[string]any{}
			for _, c := range res.Renumbered {
				renumbered = append(renumbered, map[string]any{"old": c.Old, "new": c.New, "title": c.Title})
			}
			return printJSON(map[string]any{
				"pushed": res.Pushed, "pulled": res.Pulled, "new_shared_ids": res.NewSharedIDs, "received": received, "waiting_on_you": waiting, "renumbered": renumbered,
				"blobs_uploaded": res.BlobsUploaded, "blobs_downloaded": res.BlobsDownloaded, "meta_refused": res.MetaRefused, "unverified": res.Unverified,
			})
		}
		fmt.Printf("  Pushed %d events\n", res.Pushed)
		fmt.Printf("  Pulled %d events\n", res.Pulled)
		if res.NewSharedIDs > 0 {
			fmt.Printf("  New items that got a short ID: %d\n", res.NewSharedIDs)
		}
		for _, c := range res.Renumbered {
			fmt.Printf("  Renumbered %s -> %s: %s\n", c.Old, c.New, c.Title)
		}
		if res.Unverified > 0 {
			fmt.Printf("  Not verified: %d of these are not signed in a way that could be checked, so who made them is not certain\n", res.Unverified)
		}
		if res.MetaRefused != "" {
			fmt.Printf("  Not sent: the project settings changed here (dits meta), so others do not get them: %s\n", res.MetaRefused)
		}
		if res.BlobsUploaded > 0 {
			fmt.Printf("  Uploaded %d blobs\n", res.BlobsUploaded)
		}
		if res.BlobsDownloaded > 0 {
			fmt.Printf("  Downloaded %d blobs\n", res.BlobsDownloaded)
		}
		const most = 20
		for i, ref := range received {
			if i == most {
				fmt.Printf("  and %d more\n", len(received)-most)
				break
			}
			fmt.Printf("  Changed: %s\n", ref)
		}
		fmt.Println("Sync complete.")
		if waiting > 0 {
			fmt.Printf("Waiting on you: %d (see: dits work inbox)\n", waiting)
		}
		return nil
	},
}

var remoteCmd = &cobra.Command{
	Use:   "remote",
	Short: "Manage remote server",
}

var remoteSetCmd = &cobra.Command{
	Use:   "set <url>",
	Short: "Set remote server URL",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		proj.Config.ServerURL = args[0]
		if err := proj.SaveConfig(); err != nil {
			return fmt.Errorf("saving config: %w", err)
		}
		fmt.Printf("Remote set to %s\n", args[0])
		return nil
	},
}

var remoteSetTokenCmd = &cobra.Command{
	Use:   "set-token",
	Short: "Store the remote server's access token, read from standard input",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		clear, _ := cmd.Flags().GetBool("clear")
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		if clear {
			if err := proj.SaveRemoteToken("", ""); err != nil {
				return err
			}
			fmt.Println("Access token removed.")
			return nil
		}
		if proj.Config.ServerURL == "" {
			return fmt.Errorf("no remote configured; run 'dits remote set <url>' first")
		}
		fmt.Fprint(os.Stderr, "Access token: ")
		line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		token := strings.TrimSpace(line)
		if token == "" {
			return fmt.Errorf("no token given; use --clear to remove the stored one")
		}
		if err := proj.SaveRemoteToken(proj.Config.ServerURL, token); err != nil {
			return fmt.Errorf("saving token: %w", err)
		}
		fmt.Printf("Access token saved for %s\n", proj.Config.ServerURL)
		return nil
	},
}

var remoteShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show remote server URL",
	RunE: func(cmd *cobra.Command, args []string) error {
		proj, err := loadProject()
		if err != nil {
			return err
		}
		defer proj.DB.Close()

		if proj.Config.ServerURL == "" {
			fmt.Println("No remote configured.")
		} else {
			fmt.Println(proj.Config.ServerURL)
		}
		return nil
	},
}

func init() {
	syncCmd.Flags().Bool("json", false, "Print the result as JSON")
	syncCmd.Flags().Bool("accept-bad-signatures", false, "Take changes from the server even if they are not signed by who they name")
	syncCmd.Flags().StringP("server", "s", "", "Server URL (overrides config)")

	remoteCmd.AddCommand(remoteSetCmd)
	remoteSetTokenCmd.Flags().Bool("clear", false, "Remove the stored token")
	remoteCmd.AddCommand(remoteSetTokenCmd)
	remoteCmd.AddCommand(remoteShowCmd)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
