package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// usageError is a mistake in how a command was called, as opposed to the
// command running and failing. It is printed with a pointer to the usage.
type usageError struct {
	cmd *cobra.Command
	err error
}

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

// errorText is what a failed command prints: the reason, and for a mistake in
// the call, how to call it. The full help is left out, because it buries the
// reason and costs an agent's context.
func errorText(err error) string {
	text := "Error: " + err.Error()
	var u usageError
	if errors.As(err, &u) {
		text += fmt.Sprintf("\nUsage: %s\nSee: %s --help", u.cmd.UseLine(), u.cmd.CommandPath())
	}
	return text
}

// setUpErrors makes every command under cmd report its own mistakes. Cobra by
// itself answers an unknown subcommand with help and exit status 0.
func setUpErrors(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		setUpErrors(c)
	}
	if cmd.HasSubCommands() && !cmd.Runnable() {
		cmd.Args = cobra.ArbitraryArgs
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			return unknownCommand(cmd, args[0])
		}
		return
	}
	if run := cmd.RunE; run != nil {
		if check := cmd.Args; check != nil {
			cmd.Args = func(cmd *cobra.Command, args []string) error {
				if err := check(cmd, args); err != nil {
					return usageError{cmd, err}
				}
				return nil
			}
		}
		// Cobra checks required flags late, with a plain error; check them first.
		pre := cmd.PreRunE
		cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
			if err := cmd.ValidateRequiredFlags(); err != nil {
				return usageError{cmd, err}
			}
			if pre != nil {
				return pre(cmd, args)
			}
			return nil
		}
	}
}

func flagError(cmd *cobra.Command, err error) error {
	if strings.Contains(err.Error(), "strconv.ParseFloat") {
		text, _, _ := strings.Cut(err.Error(), ": strconv.")
		err = errors.New(text + "; give a number from 0 to 1, e.g. 0.8 for 80%")
	}
	// In "dits work claim ACME-1 --for 5m", the unknown command is the mistake.
	if args := cmd.Flags().Args(); cmd.HasSubCommands() && len(args) > 0 {
		return unknownCommand(cmd, args[0])
	}
	return usageError{cmd, err}
}

func unknownCommand(cmd *cobra.Command, name string) error {
	msg := fmt.Sprintf("unknown command %q for %q", name, cmd.CommandPath())
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2
	}
	s := cmd.SuggestionsFor(name)
	if cmd == rootCmd && len(s) == 0 {
		for _, c := range workCmd.Commands() {
			if c.Name() == name || slices.Contains(c.SuggestFor, name) {
				s = append(s, "dits work "+c.Name())
			}
		}
	}
	if len(s) > 0 {
		msg += "; did you mean " + strings.Join(s, " or ") + "?"
	}
	return usageError{cmd, errors.New(msg)}
}

// takesText lets a command's main text follow the ID, as in
// "dits work checkpoint ACME-1 'Half done'", instead of using its flag.
func takesText(cmd *cobra.Command, flag string) { textArg(cmd, flag, 1) }

// textArg lets the argument after the first ids ones stand for a flag.
func textArg(cmd *cobra.Command, flag string, ids int) {
	f := cmd.Flags().Lookup(flag)
	if _, required := f.Annotations[cobra.BashCompOneRequiredFlag]; required {
		cmd.Use = strings.TrimSuffix(cmd.Use, " ["+flag+"]") + " <" + flag + ">"
	} else {
		cmd.Use += " [" + flag + "]"
	}
	f.Usage = strings.TrimSuffix(f.Usage, " (required)") + " (same as the " + flag + " argument)"
	cmd.Args = func(cmd *cobra.Command, args []string) error {
		switch {
		case len(args) < ids:
			return errors.New("missing work item ID")
		case len(args) == ids:
			return nil
		case len(args) > ids+1:
			return fmt.Errorf("too many arguments; put the %s in quotes", flag)
		case cmd.Flags().Changed(flag):
			return fmt.Errorf("%s given twice, as an argument and as --%s", flag, flag)
		}
		return cmd.Flags().Set(flag, args[ids]) // also satisfies a required flag
	}
}

// helpOrUnknown is the help function: it answers "dits work nonsense --help"
// as the mistake it is, instead of with help for something else.
func helpOrUnknown(help func(*cobra.Command, []string)) func(*cobra.Command, []string) {
	return func(cmd *cobra.Command, args []string) {
		if rest := cmd.Flags().Args(); cmd.HasSubCommands() && len(rest) > 0 {
			fmt.Fprintln(os.Stderr, errorText(unknownCommand(cmd, rest[0])))
			os.Exit(1)
		}
		help(cmd, args)
	}
}
