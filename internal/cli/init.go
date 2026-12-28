package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/lenulus/pf/internal/project"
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
		fmt.Printf("You are %s here. Others need this ID to hand you work.\n", proj.Config.ActorID)
		fmt.Println("To share the project, everyone runs init with the same key, then: dits remote set <url>, and dits sync")
		return nil
	},
}

func init() {
	initCmd.Flags().StringP("project", "p", "", "Project key (e.g., MYPROJ)")
	initCmd.MarkFlagRequired("project")
}
