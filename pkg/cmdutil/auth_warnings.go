package cmdutil

import "github.com/spf13/cobra"

const skipAuthWarningsAnnotation = "skipAuthWarnings"

// DisableAuthWarnings stops gh from printing authentication warnings, such as a skipped token refresh, when cmd
// exits. It is meant for commands that report those warnings by other means.
func DisableAuthWarnings(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[skipAuthWarningsAnnotation] = "true"
}

// IsAuthWarningsEnabled reports whether gh should print authentication warnings when cmd exits.
func IsAuthWarningsEnabled(cmd *cobra.Command) bool {
	return cmd.Annotations[skipAuthWarningsAnnotation] != "true"
}
