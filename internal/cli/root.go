package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/lenulus/dits/internal/domain"
	"github.com/lenulus/dits/internal/logging"
	"github.com/lenulus/dits/internal/project"
	"github.com/lenulus/dits/internal/workops"
	"github.com/spf13/cobra"
)

// cliLogger is configured by the persistent flags on rootCmd. CLI shims
// pass it into workops.SetLogger so the same observability schema the
// MCP server emits is available from `dits` invocations as well.
var cliLogger *slog.Logger = logging.Discard()

var (
	flagLogLevel  string
	flagLogFormat string
	flagAgent     string
	flagModel     string
)

// loadProject discovers and opens the project from cwd. Thin delegate to
// workops.Open so non-work CLI commands share the same discovery path as
// the work CLI and the MCP server.
func loadProject() (*project.Project, error) {
	w, err := workops.Open(workops.Options{Agent: flagAgent, Model: flagModel})
	if err != nil {
		return nil, err
	}
	w.SetLogger(cliLogger)
	return w.Proj, nil
}

// loadMeta and resolveWorkItem delegate to workops so the meta-loading and
// reference resolution logic lives in exactly one place.
func loadMeta(ctx context.Context, proj *project.Project) (*domain.MetaConfig, error) {
	w := &workops.WorkOps{Proj: proj}
	w.SetLogger(cliLogger)
	return w.LoadMeta(ctx)
}

func signEvent(proj *project.Project, e *domain.Event) error {
	w := &workops.WorkOps{Proj: proj}
	w.SetLogger(cliLogger)
	return w.SignEvent(e)
}

func resolveWorkItem(ctx context.Context, proj *project.Project, ref string) (*domain.WorkItem, error) {
	w := &workops.WorkOps{Proj: proj}
	w.SetLogger(cliLogger)
	return w.ResolveWorkItem(ctx, ref)
}

var rootCmd = &cobra.Command{
	Use:   "dits",
	Short: "Distributed Issue Tracking System",
	Long:  "DITS tracks work that people and agents share. To find, do or plan work, start with: dits work --help",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		level, err := logging.Parse(flagLogLevel)
		if err != nil {
			return err
		}
		cliLogger = logging.New(os.Stderr, level, flagLogFormat)
		if !cmd.Flags().Changed("log-level") {
			cliLogger = slog.New(withoutRejections{cliLogger.Handler()})
		}
		cmd.SetContext(logging.WithRequestID(cmd.Context(), logging.NewRequestID()))
		return nil
	},
}

// withoutRejections drops the log line for a refused event, because the command
// reports the same reason as its error.
type withoutRejections struct{ slog.Handler }

func (h withoutRejections) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "event rejected" {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

func (h withoutRejections) WithAttrs(a []slog.Attr) slog.Handler {
	return withoutRejections{h.Handler.WithAttrs(a)}
}

func (h withoutRejections) WithGroup(name string) slog.Handler {
	return withoutRejections{h.Handler.WithGroup(name)}
}

func Execute() {
	rootCmd.SilenceErrors = true
	rootCmd.SilenceUsage = true
	rootCmd.SetFlagErrorFunc(flagError)
	rootCmd.SetHelpFunc(helpOrUnknown(rootCmd.HelpFunc()))
	groupWorkCommands()
	setUpErrors(rootCmd)
	err := rootCmd.Execute()
	var status exitStatus
	if err != nil && !errors.As(err, &status) {
		fmt.Fprintln(os.Stderr, errorText(err))
	}
	if code := exitCode(err); code != 0 {
		os.Exit(code)
	}
}

// Exit statuses that tell a script, without reading the text, whether to go on
// waiting for work.
const (
	exitNoneReady = 3 // there is unfinished work, but none to pick up now
	exitAllDone   = 4 // there is no unfinished work
)

// exitStatus ends a command with that status, when it has said all there is
// to say itself.
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

func exitCode(err error) int {
	var status exitStatus
	switch {
	case err == nil:
		return 0
	case errors.As(err, &status):
		return int(status)
	case errors.As(err, new(*workops.NothingFreeError)):
		return exitNoneReady
	case errors.As(err, new(*workops.AllDoneError)):
		return exitAllDone
	}
	return 1
}

func init() {
	rootCmd.PersistentFlags().StringVar(&flagLogLevel, "log-level", "warn", "log level: error, warn, info, debug, trace")
	rootCmd.PersistentFlags().StringVar(&flagLogFormat, "log-format", "text", "log format: text or json")

	rootCmd.PersistentFlags().StringVar(&flagAgent, "as", "", "agent name to act as, where several agents share this folder (default: $DITS_AGENT)")
	rootCmd.PersistentFlags().StringVar(&flagModel, "model", "", "model that the agent runs on, kept with what it writes (default: $DITS_MODEL)")

	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(workCmd)
	rootCmd.AddCommand(syncCmd)
	rootCmd.AddCommand(remoteCmd)
	rootCmd.AddCommand(metaCmd)
	rootCmd.AddCommand(identityCmd)
}
