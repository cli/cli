package refreshtoken

import (
	"os/signal"
	"syscall"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/spf13/cobra"
)

// RefreshTokenOptions holds the inputs of the hidden auth refresh-token command.
type RefreshTokenOptions struct {
	IO     *iostreams.IOStreams
	Config func() (gh.Config, error)

	Hostname string
	Username string
	Command  string
}

// NewCmdRefreshToken returns the hidden command that another gh process starts, detached from itself, to refresh
// an expiring token. Running the refresh in a separate process lets it complete and store the rotated credential even
// when the gh process that needs the token is killed while waiting.
func NewCmdRefreshToken(f *cmdutil.Factory, runF func(*RefreshTokenOptions) error) *cobra.Command {
	opts := &RefreshTokenOptions{
		IO:     f.IOStreams,
		Config: f.Config,
	}

	cmd := &cobra.Command{
		Use:    config.DetachedRefreshCommand,
		Short:  "Refresh a token on behalf of another gh process",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if runF != nil {
				return runF(opts)
			}
			return refreshTokenRun(opts)
		},
	}

	cmd.Flags().StringVar(&opts.Hostname, "hostname", "", "The host of the account whose token to refresh")
	cmd.Flags().StringVar(&opts.Username, "user", "", "The account whose token to refresh")
	cmd.Flags().StringVar(&opts.Command, "command", "", "The command of the gh process that needs the token")
	_ = cmd.MarkFlagRequired("hostname")
	_ = cmd.MarkFlagRequired("user")

	// Warnings travel in the report, so the gh process that started us must not also get them on standard error.
	cmdutil.DisableAuthWarnings(cmd)

	return cmd
}

func refreshTokenRun(opts *RefreshTokenOptions) error {
	// The gh process that started us may be gone by the time we report. Writing the report must then fail quietly
	// rather than kill us with SIGPIPE, although by then the refreshed token is already stored.
	signal.Ignore(syscall.SIGPIPE)

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()
	// Report refresh telemetry against the command that needed the token, not this one.
	if opts.Command != "" {
		authCfg.SetTelemetryCommand(opts.Command)
	}

	_, status, err := authCfg.TokenForUserWithRefresh(opts.Hostname, opts.Username)
	return config.WriteDetachedRefreshReport(opts.IO.Out, status, err, authCfg.Warnings())
}
