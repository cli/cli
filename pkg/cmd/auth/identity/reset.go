package identity

import (
	"context"
	"fmt"
	"strings"

	"github.com/MakeNowJust/heredoc"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// ResetOptions holds flags and dependencies for `gh auth identity reset`.
type ResetOptions struct {
	IO       *iostreams.IOStreams
	Store    func() *idstore.Store
	Prompter deletePrompter
	Context  context.Context

	Confirmed bool
}

// NewCmdReset returns the `gh auth identity reset` command.
func NewCmdReset(f *cmdutil.Factory, runF func(*ResetOptions) error) *cobra.Command {
	opts := &ResetOptions{
		IO:       f.IOStreams,
		Store:    defaultStoreFunc(f),
		Prompter: f.Prompter,
	}

	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Remove all managed identities, bindings, and Git config includes",
		Long: heredoc.Docf(`
			Remove all %[1]sgh%[1]s-managed multi-account identities, scope bindings,
			scoped Git credential configs, and the managed %[1]s[include]%[1]s entry in your
			global Git configuration.

			Repository files, commits, worktrees, unrelated Git configuration entries,
			and saved accounts or tokens in %[1]shosts.yml%[1]s are never modified or deleted.

			In a terminal, reset prompts for confirmation. %[1]s--yes%[1]s skips the prompt
			and is required when not running interactively.
		`, "`"),
		Example: heredoc.Doc(`
			# Reset all managed multi-account configuration with confirmation
			$ gh auth identity reset

			# Reset without prompting
			$ gh auth identity reset --yes
		`),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Context = cmd.Context()

			if !opts.IO.CanPrompt() && !opts.Confirmed {
				return cmdutil.FlagErrorf("`--yes` required when not running interactively")
			}

			if runF != nil {
				return runF(opts)
			}
			return resetRun(opts)
		},
	}

	cmd.Flags().BoolVarP(&opts.Confirmed, "yes", "y", false, "Confirm reset without prompting")

	return cmd
}

func resetRun(opts *ResetOptions) error {
	if !opts.IO.CanPrompt() && !opts.Confirmed {
		return cmdutil.FlagErrorf("`--yes` required when not running interactively")
	}

	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	store := opts.Store()
	inspect, err := store.InspectReset(ctx)
	if err != nil {
		return err
	}

	if !inspect.HasAnything() && inspect.GlobalIncludeCheckErr == nil {
		fmt.Fprintln(opts.IO.ErrOut, "Nothing to reset: no managed identities, bindings, or global Git config includes found.")
		return nil
	}

	cs := opts.IO.ColorScheme()
	fmt.Fprintf(opts.IO.ErrOut, "%s Resetting `gh` multi-account configuration will remove:\n", cs.WarningIcon())
	fmt.Fprintf(opts.IO.ErrOut, "  - All saved identity profiles in identities/ (%s)\n", formatInspectIdentities(inspect))
	fmt.Fprintf(opts.IO.ErrOut, "  - All repository and directory bindings in auth.gitconfig (%s)\n", formatInspectBindings(inspect))
	fmt.Fprintf(opts.IO.ErrOut, "  - Managed scoped Git credential helper configs in credentials/ (%s)\n", formatInspectCredentials(inspect))
	fmt.Fprintf(opts.IO.ErrOut, "  - The managed [include] entry in global Git config (%s)\n", formatInspectGlobalInclude(inspect))
	fmt.Fprintln(opts.IO.ErrOut, "  Repository files, commits, worktrees, and saved accounts/tokens in hosts.yml will not be modified or deleted.")

	if !opts.Confirmed {
		confirmed, err := opts.Prompter.Confirm("Reset all multi-account identities, bindings, and managed Git config?", false)
		if err != nil {
			return fmt.Errorf("could not prompt: %w", err)
		}
		if !confirmed {
			return cmdutil.CancelError
		}
	}

	res, err := store.Reset(ctx)
	if err != nil {
		return err
	}
	if !res.AnythingRemoved() {
		fmt.Fprintln(opts.IO.ErrOut, "Nothing to reset: no managed identities, bindings, or global Git config includes found.")
		return nil
	}

	fmt.Fprintf(opts.IO.ErrOut, "%s Reset `gh` multi-account configuration\n", cs.SuccessIcon())
	if len(res.RemovedIdentities) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "  Removed %d identity %s: %s\n",
			len(res.RemovedIdentities), pluralize(len(res.RemovedIdentities), "profile", "profiles"), strings.Join(res.RemovedIdentities, ", "))
	}
	if len(res.RemovedAttributionFiles) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "  Removed %d attribution %s\n",
			len(res.RemovedAttributionFiles), pluralize(len(res.RemovedAttributionFiles), "config", "configs"))
	}
	if res.AuthConfigRemoved {
		if res.BindingsParseable {
			fmt.Fprintf(opts.IO.ErrOut, "  Removed auth.gitconfig (%d %s)\n",
				res.BindingsRemoved, pluralize(res.BindingsRemoved, "binding", "bindings"))
		} else {
			fmt.Fprintln(opts.IO.ErrOut, "  Removed auth.gitconfig (malformed config)")
		}
	}
	if len(res.RemovedCredentials) > 0 {
		fmt.Fprintf(opts.IO.ErrOut, "  Removed %d credential %s\n",
			len(res.RemovedCredentials), pluralize(len(res.RemovedCredentials), "config", "configs"))
	}
	if res.GlobalIncludeRemoved {
		fmt.Fprintln(opts.IO.ErrOut, "  Removed managed [include] entry from global Git config")
	}
	fmt.Fprintln(opts.IO.ErrOut, "  Repository files, commits, worktrees, and saved accounts in hosts.yml were not modified.")

	return nil
}

func formatInspectIdentities(inspect idstore.ResetInspectResult) string {
	if len(inspect.IdentityFiles) == 0 {
		if len(inspect.AttributionFiles) > 0 {
			return fmt.Sprintf("%d attribution %s",
				len(inspect.AttributionFiles),
				pluralize(len(inspect.AttributionFiles), "config", "configs"))
		}
		return "none found"
	}
	summary := fmt.Sprintf("%d %s: %s",
		len(inspect.IdentityFiles),
		pluralize(len(inspect.IdentityFiles), "profile", "profiles"),
		strings.Join(inspect.IdentityFiles, ", "))
	if len(inspect.MalformedIdentities) > 0 {
		summary += fmt.Sprintf("; %d malformed", len(inspect.MalformedIdentities))
	}
	if len(inspect.AttributionFiles) > 0 {
		summary += fmt.Sprintf("; %d attribution %s",
			len(inspect.AttributionFiles),
			pluralize(len(inspect.AttributionFiles), "config", "configs"))
	}
	return summary
}

func formatInspectBindings(inspect idstore.ResetInspectResult) string {
	if !inspect.HasAuthConfig {
		return "none found"
	}
	if !inspect.BindingsParseable {
		return "malformed config; will still be removed"
	}
	return fmt.Sprintf("%d %s", inspect.BindingsCount, pluralize(inspect.BindingsCount, "binding", "bindings"))
}

func formatInspectCredentials(inspect idstore.ResetInspectResult) string {
	if len(inspect.CredentialFiles) == 0 {
		return "none found"
	}
	return fmt.Sprintf("%d %s", len(inspect.CredentialFiles), pluralize(len(inspect.CredentialFiles), "file", "files"))
}

func formatInspectGlobalInclude(inspect idstore.ResetInspectResult) string {
	if inspect.GlobalIncludeCheckErr != nil {
		return "could not inspect global Git config; reset will still attempt removal"
	}
	if !inspect.GlobalIncludePresent {
		return "not currently present"
	}
	if len(inspect.GlobalIncludeOrigins) > 0 {
		return strings.Join(inspect.GlobalIncludeOrigins, ", ")
	}
	return "present"
}
