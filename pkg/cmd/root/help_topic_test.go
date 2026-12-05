package root

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCmdHelpTopic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		topic               helpTopic
		args                []string
		flags               []string
		errorAssertion      require.ErrorAssertionFunc
		expectedAnnotations map[string]string
	}{
		{
			name:           "when there are no args or flags, prints the long message to stdout",
			topic:          helpTopic{name: "test-topic", long: "test-topic-long"},
			args:           []string{},
			flags:          []string{},
			errorAssertion: require.NoError,
		},
		{
			name:           "when an arg is provided, it is ignored and help is printed",
			topic:          helpTopic{name: "test-topic"},
			args:           []string{"anything"},
			flags:          []string{},
			errorAssertion: require.NoError,
		},
		{
			name:           "when a flag is provided, returns an error",
			topic:          helpTopic{name: "test-topic"},
			args:           []string{},
			flags:          []string{"--anything"},
			errorAssertion: require.Error,
		},
		{
			name:           "when there is an example, include it in the stdout",
			topic:          helpTopic{name: "test-topic", example: "test-topic-example"},
			args:           []string{},
			flags:          []string{},
			errorAssertion: require.NoError,
		},
		{
			name:           "sets important markdown annotations on the command",
			topic:          helpTopic{name: "test-topic"},
			args:           []string{},
			flags:          []string{},
			errorAssertion: require.NoError,
			expectedAnnotations: map[string]string{
				"disableAccountOverride": "true",
				"markdown:generate":      "true",
				"markdown:basename":      "gh_help_test-topic",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ios, _, stdout, _ := iostreams.Test()

			cmd := NewCmdHelpTopic(ios, tt.topic)
			cmd.SetArgs(append(tt.args, tt.flags...))

			_, err := cmd.ExecuteC()
			tt.errorAssertion(t, err)

			if tt.topic.long != "" {
				require.Contains(t, stdout.String(), tt.topic.long)
			}

			if tt.topic.example != "" {
				require.Contains(t, stdout.String(), tt.topic.example)
			}

			if len(tt.expectedAnnotations) > 0 {
				require.Equal(t, cmd.Annotations, tt.expectedAnnotations)
			}
		})
	}
}

func TestMultiAccountHelpTopicGating(t *testing.T) {
	t.Run("hidden from root help and unknown when multi-account gate is off even if an alias or extension has the same name", func(t *testing.T) {
		t.Setenv(cmdutil.EnvExperimentalMultiAccount, "")
		f := newTestRootFactory(t, nil)
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		assert.Nil(t, findCommand(rootCmd, "multi-account"))

		// Simulate a user extension or alias named "multi-account" while the gate is off.
		rootCmd.AddCommand(&cobra.Command{Use: "multi-account", Short: "User extension"})

		var buf bytes.Buffer
		WriteHelp(&buf, f.IOStreams.ColorScheme(), rootCmd)
		helpText := buf.String()
		_, afterTopics, found := strings.Cut(helpText, "HELP TOPICS")
		require.True(t, found)
		topicsSection, _, _ := strings.Cut(afterTopics, "\n\n")
		assert.NotContains(t, topicsSection, "multi-account:")
	})

	t.Run("registered, rendered without --account in generated markdown, and shown in root help when enabled", func(t *testing.T) {
		t.Setenv(cmdutil.EnvExperimentalMultiAccount, "1")
		ios, _, stdout, _ := iostreams.Test()
		f := newTestRootFactory(t, nil)
		f.IOStreams = ios
		rootCmd, err := NewCmdRoot(f, &telemetry.NoOpService{}, "1.0.0", "")
		require.NoError(t, err)

		topicCmd := findCommand(rootCmd, "multi-account")
		require.NotNil(t, topicCmd)
		assert.Equal(t, "true", topicCmd.Annotations["markdown:generate"])
		assert.Equal(t, "gh_help_multi-account", topicCmd.Annotations["markdown:basename"])
		assert.False(t, cmdutil.IsAccountOverrideEnabled(topicCmd))

		var rootHelp bytes.Buffer
		WriteHelp(&rootHelp, f.IOStreams.ColorScheme(), rootCmd)
		assert.Contains(t, rootHelp.String(), "multi-account:")

		rootCmd.SetArgs([]string{"help", "multi-account"})
		require.NoError(t, rootCmd.Execute())

		out := stdout.String()
		assert.Contains(t, out, "PRECEDENCE")
		assert.Contains(t, out, "GH_TOKEN")
		assert.Contains(t, out, "GH_ACCOUNT")
		assert.Contains(t, out, "gh auth identity")
		assert.Contains(t, out, "gh auth use --explain")
		assert.Contains(t, out, "Git 2.26")
	})
}
