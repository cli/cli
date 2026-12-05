package cmdutil

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/spf13/cobra"
)

const (
	disableAccountOverrideAnnotation = "disableAccountOverride"
	leadingAccountAnnotation         = "ghLeadingAccountOverride"
	hasLeadingAccountAnnotation      = "ghHasLeadingAccountOverride"
)

// UnsupportedAccountFlagError is returned when --account is supplied to a
// command that disables account override (such as gh auth).
type UnsupportedAccountFlagError struct {
	CommandPath string
}

func (e *UnsupportedAccountFlagError) Error() string {
	return fmt.Sprintf("`--account` is not supported for `%s`", e.CommandPath)
}

type disabledAccountFlagValue struct {
	cmd *cobra.Command
}

func (v *disabledAccountFlagValue) String() string { return "" }
func (v *disabledAccountFlagValue) Type() string   { return "string" }
func (v *disabledAccountFlagValue) Set(string) error {
	return &UnsupportedAccountFlagError{CommandPath: v.cmd.CommandPath()}
}

// InstallDisabledAccountFlag attaches a hidden persistent --account shadow flag
// to a command annotated with DisableAccountOverride. Hiding the shadow flag
// suppresses --account in help and shell completion across the subtree while
// returning an UnsupportedAccountFlagError (including for non-runnable group
// commands like `gh auth --account alice`) if the flag is explicitly passed.
// Subcommands that define their own local --account flag cleanly shadow this
// persistent flag.
func InstallDisabledAccountFlag(cmd *cobra.Command) {
	if cmd == nil || cmd.Annotations == nil || cmd.Annotations[disableAccountOverrideAnnotation] != "true" {
		return
	}
	if cmd.PersistentFlags().Lookup("account") == nil {
		cmd.PersistentFlags().Var(&disabledAccountFlagValue{cmd: cmd}, "account", "")
		_ = cmd.PersistentFlags().MarkHidden("account")
	}
}

// EnvExperimentalMultiAccount enables Core HTTPS multi-account features while
// feature flag integration is decoupled. Set to a truthy value (for example "1"
// or "true") to opt in; unset, "", "0", "false", and "no" keep it disabled.
const EnvExperimentalMultiAccount = "GH_EXPERIMENTAL_MULTI_ACCOUNT"

// IsMultiAccountEnabled reports whether Core HTTPS multi-account support is
// active for this invocation. It is kept behind this single helper so future
// feature-flag wiring can replace the check in one place.
func IsMultiAccountEnabled(_ *Factory) bool {
	val, ok := os.LookupEnv(EnvExperimentalMultiAccount)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "0", "false", "no":
		return false
	default:
		return true
	}
}

// DisableAccountOverride marks cmd and its descendants as ineligible for the
// global --account flag and GH_ACCOUNT invocation override.
func DisableAccountOverride(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[disableAccountOverrideAnnotation] = "true"
}

// IsAccountOverrideEnabled reports whether cmd accepts the global --account
// flag and GH_ACCOUNT invocation override.
func IsAccountOverrideEnabled(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	switch cmd.Name() {
	case "help", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return false
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Annotations != nil && c.Annotations[disableAccountOverrideAnnotation] == "true" {
			return false
		}
	}
	return true
}

// SetLeadingAccountOverride records a pre-command root --account value on
// rootCmd so DisableFlagParsing commands receive it without inspecting or
// stripping flags that appear after the command name.
func SetLeadingAccountOverride(rootCmd *cobra.Command, account string) {
	if rootCmd == nil {
		return
	}
	if rootCmd.Annotations == nil {
		rootCmd.Annotations = map[string]string{}
	}
	rootCmd.Annotations[hasLeadingAccountAnnotation] = "true"
	rootCmd.Annotations[leadingAccountAnnotation] = account
}

// LeadingAccountOverride returns the pre-command root --account value recorded
// on cmd's root command, if any.
func LeadingAccountOverride(cmd *cobra.Command) (string, bool) {
	if cmd == nil {
		return "", false
	}
	rootCmd := cmd.Root()
	if rootCmd == nil || rootCmd.Annotations == nil {
		return "", false
	}
	if rootCmd.Annotations[hasLeadingAccountAnnotation] != "true" {
		return "", false
	}
	return rootCmd.Annotations[leadingAccountAnnotation], true
}

// ClearLeadingAccountOverride clears any pre-command root --account value
// recorded on cmd's root command.
func ClearLeadingAccountOverride(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	rootCmd := cmd.Root()
	if rootCmd == nil || rootCmd.Annotations == nil {
		return
	}
	delete(rootCmd.Annotations, hasLeadingAccountAnnotation)
	delete(rootCmd.Annotations, leadingAccountAnnotation)
}

// PrepareAccountArgs extracts leading root-level --account flags appearing
// before the first subcommand when the resolved target command disables flag
// parsing (extensions, aliases, extension exec, copilot). Doing this before
// Cobra strips the command name preserves any --account flags typed after the
// command name for the target executable itself.
func PrepareAccountArgs(rootCmd *cobra.Command, f *Factory, args []string) ([]string, *cobra.Command, error) {
	ClearLeadingAccountOverride(rootCmd)
	if rootCmd == nil || !IsMultiAccountEnabled(f) || len(args) == 0 {
		return args, nil, nil
	}

	var (
		stripped       = make([]string, 0, len(args))
		leadingAccount string
		hasLeading     bool
		i              int
	)
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			stripped = append(stripped, args[i:]...)
			break
		}
		if arg == "--account" {
			if i+1 >= len(args) {
				return nil, rootCmd, FlagErrorf("flag needs an argument: --account")
			}
			leadingAccount = args[i+1]
			hasLeading = true
			i += 2
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--account="); ok {
			leadingAccount = val
			hasLeading = true
			i++
			continue
		}
		if arg == "--help" || strings.HasPrefix(arg, "--help=") ||
			arg == "--version" || strings.HasPrefix(arg, "--version=") {
			stripped = append(stripped, arg)
			i++
			continue
		}
		stripped = append(stripped, args[i:]...)
		break
	}

	if !hasLeading {
		return args, nil, nil
	}
	if len(stripped) > 0 && (stripped[0] == cobra.ShellCompRequestCmd || stripped[0] == cobra.ShellCompNoDescRequestCmd) {
		return args, nil, nil
	}

	targetCmd, _, findErr := rootCmd.Find(stripped)
	if findErr != nil || targetCmd == nil || !targetCmd.DisableFlagParsing {
		// Hand unknown commands, unknown flags, and standard commands back to
		// Cobra unchanged so normal flag parsing and error formatting apply.
		return args, nil, nil //nolint:nilerr
	}

	if !IsAccountOverrideEnabled(targetCmd) {
		return nil, targetCmd, FlagErrorWrap(&UnsupportedAccountFlagError{CommandPath: targetCmd.CommandPath()})
	}
	account := strings.TrimSpace(leadingAccount)
	if account == "" {
		return nil, targetCmd, FlagErrorf("`--account` requires an account login")
	}

	SetLeadingAccountOverride(rootCmd, account)
	return stripped, nil, nil
}

// AccountEnv returns invocation-local environment overrides (such as
// GH_ACCOUNT=<login>) for child processes when multi-account support is enabled
// and an account selection is active.
func AccountEnv(f *Factory) []string {
	if f == nil || !IsMultiAccountEnabled(f) || f.AccountResolver == nil {
		return nil
	}
	sel := f.AccountResolver.Selection()
	if sel.Account == "" {
		return nil
	}
	return []string{"GH_ACCOUNT=" + sel.Account}
}

// MergeEnv returns a copy of base with entries replaced or appended from
// overrides without mutating base or the process environment. Variable names
// are compared case-insensitively on Windows and case-sensitively elsewhere.
func MergeEnv(base, overrides []string) []string {
	overrideKeys := make([]string, 0, len(overrides))
	for _, entry := range overrides {
		if k, _, ok := strings.Cut(entry, "="); ok && k != "" {
			overrideKeys = append(overrideKeys, k)
		}
	}
	result := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && slices.ContainsFunc(overrideKeys, func(ov string) bool {
			return envKeyEqual(k, ov)
		}) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, overrides...)
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// ApplyAccountSelection validates the global --account flag (if passed) and
// applies --account or GH_ACCOUNT to f.AccountResolver for this invocation.
// Validation of whether the account exists on a target host is intentionally
// deferred to per-host resolution so commands do not guess target hosts up front.
func ApplyAccountSelection(cmd *cobra.Command, f *Factory) error {
	if cmd == nil || f == nil || f.AccountResolver == nil {
		return nil
	}
	if !IsMultiAccountEnabled(f) {
		f.AccountResolver.SetSelection(authresolve.Selection{})
		return nil
	}
	// Never reject --account inside Cobra's internal shell completion commands;
	// completion inspects the target command line (for example `gh __complete --account bob pr list --li`).
	if cmd.Name() == cobra.ShellCompRequestCmd || cmd.Name() == cobra.ShellCompNoDescRequestCmd {
		f.AccountResolver.SetSelection(authresolve.Selection{})
		return nil
	}

	var rootFlagChanged bool
	var rootFlagValue string
	if cmd.DisableFlagParsing {
		if acc, ok := LeadingAccountOverride(cmd); ok {
			rootFlagChanged = true
			rootFlagValue = acc
		}
	} else {
		rootCmd := cmd.Root()
		if rootCmd != nil {
			rootFlag := rootCmd.PersistentFlags().Lookup("account")
			flag := cmd.Flags().Lookup("account")
			if rootFlag != nil && flag == rootFlag && flag.Changed {
				rootFlagChanged = true
				rootFlagValue = flag.Value.String()
			}
		}
	}

	if rootFlagChanged {
		if !IsAccountOverrideEnabled(cmd) {
			f.AccountResolver.SetSelection(authresolve.Selection{})
			return FlagErrorWrap(&UnsupportedAccountFlagError{CommandPath: cmd.CommandPath()})
		}
		account := strings.TrimSpace(rootFlagValue)
		if account == "" {
			f.AccountResolver.SetSelection(authresolve.Selection{})
			return FlagErrorf("`--account` requires an account login")
		}
		f.AccountResolver.SetSelection(authresolve.Selection{
			Account: account,
			Source:  authresolve.SourceFlag,
		})
		return nil
	}

	if IsAccountOverrideEnabled(cmd) {
		if envAccount := strings.TrimSpace(os.Getenv("GH_ACCOUNT")); envAccount != "" {
			f.AccountResolver.SetSelection(authresolve.Selection{
				Account: envAccount,
				Source:  authresolve.SourceEnvAccount,
			})
			return nil
		}
	}

	f.AccountResolver.SetSelection(authresolve.Selection{})
	return nil
}
