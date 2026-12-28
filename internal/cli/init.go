package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Set up a project here, new or shared",
	Long:  "Set up a project in this directory. To join one that others share through a server, use the same key, then run: dits remote set <url>, and dits sync",
	RunE: func(cmd *cobra.Command, args []string) error {
		projectKey, _ := cmd.Flags().GetString("project")
		if projectKey == "" {
			return fmt.Errorf("--project is required")
		}
		projectKey = strings.ToUpper(projectKey)

		name, _ := cmd.Flags().GetString("name")
		if name != "" { // before anything is created
			if err := domain.ValidateActorName(name); err != nil {
				return err
			}
		}

		dir, err := os.Getwd()
		if err != nil {
			return err
		}

		proj, err := project.Init(dir, projectKey)
		if err != nil {
			return fmt.Errorf("initializing project: %w", err)
		}
		defer proj.DB.Close()

		fmt.Printf("Initialized DITS project '%s' in %s\n", projectKey, dir)
		if name == "" {
			fmt.Printf("You are %s here. Choose a name that others can use for you: dits identity name <name>\n", proj.Config.ActorID)
		} else {
			w := workops.WorkOps{Proj: proj}
			if err := w.SetName(cmd.Context(), name); err != nil {
				return err
			}
			fmt.Printf("You are %s here (%s)\n", name, proj.Config.ActorID)
		}
		fmt.Println("To share the project, everyone runs init with the same key, then: dits remote set <url>, and dits sync")
		return nil
	},
}

func init() {
	initCmd.Flags().StringP("project", "p", "", "Project key (e.g., MYPROJ)")
	initCmd.Flags().StringP("name", "n", "", "Your name here, for others to use (e.g., alice)")
	initCmd.MarkFlagRequired("project")
}
