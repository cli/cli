package use

import (
	"context"
	"fmt"
	"strings"

	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
)

type explainExport struct {
	Host       string                           `json:"host"`
	Cwd        string                           `json:"cwd"`
	Scope      idstore.ExplainScope             `json:"scope"`
	Effective  idstore.ExplainEffective         `json:"effective"`
	Precedence []idstore.ExplainPrecedenceLevel `json:"precedence"`
	Git        idstore.ExplainGitProvenance     `json:"git"`
	Warnings   []string                         `json:"warnings"`
}

func (e explainExport) ExportData(fields []string) map[string]any {
	return cmdutil.StructExportData(e, fields)
}

func explainRun(ctx context.Context, opts *UseOptions) error {
	var flagHost string
	if opts.Hostname != "" {
		var err error
		flagHost, err = idstore.NormalizeHost(opts.Hostname)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

	var flagOwner string
	if opts.Owner != "" {
		var err error
		flagOwner, err = idstore.NormalizeOwner(opts.Owner)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}

	report, err := idstore.Explain(ctx, idstore.ExplainOptions{
		Store:            opts.Store(),
		AuthConfig:       cfg.Authentication(),
		GitClient:        opts.GitClient,
		Cwd:              opts.Cwd,
		Hostname:         flagHost,
		Owner:            flagOwner,
		EnvLookup:        opts.EnvLookup,
		RepoRemoteHosts:  opts.RepoRemoteHosts,
		DetectSSHRemotes: opts.DetectSSHRemotes,
	})
	if err != nil {
		return err
	}

	warnings := report.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if opts.Exporter != nil {
		return opts.Exporter.Write(opts.IO, explainExport{
			Host:       report.Host,
			Cwd:        report.Cwd,
			Scope:      report.Scope,
			Effective:  report.Effective,
			Precedence: report.Precedence,
			Git:        report.Git,
			Warnings:   warnings,
		})
	}

	renderExplainHuman(opts.IO, report)
	return nil
}

func renderExplainHuman(ios *iostreams.IOStreams, report idstore.ExplainReport) {
	w := ios.Out
	cs := ios.ColorScheme()

	fmt.Fprintf(w, "Host:      %s\n", cs.Bold(report.Host))
	fmt.Fprintf(w, "Directory: %s\n", report.Cwd)
	fmt.Fprintf(w, "Scope:     %s\n", formatExplainScope(report.Scope))

	fmt.Fprintf(w, "\n%s\n", cs.Bold("Effective authentication"))
	fmt.Fprintf(w, "  Source:   %s\n", formatEffectiveSource(report.Effective.Source))
	if report.Effective.EnvVar != "" {
		fmt.Fprintf(w, "  Variable: %s\n", cs.Bold(report.Effective.EnvVar))
	}
	if report.Effective.Identity != "" {
		fmt.Fprintf(w, "  Identity: %s\n", cs.Bold(report.Effective.Identity))
	}
	if report.Effective.SSHHost != "" {
		fmt.Fprintf(w, "  SSH host: %s\n", cs.Bold(report.Effective.SSHHost))
	}
	if report.Effective.Account != "" {
		fmt.Fprintf(w, "  Account:  %s (%s)\n", cs.Bold(report.Effective.Account), colorExplainStatus(cs, report.Effective.Status))
	} else if report.Effective.Source == idstore.ExplainLevelActiveAccount && report.Effective.Status == idstore.ExplainStatusLoggedIn {
		fmt.Fprintf(w, "  Account:  stored token (username unknown, %s)\n", colorExplainStatus(cs, report.Effective.Status))
	} else {
		fmt.Fprintf(w, "  Status:   %s\n", colorExplainStatus(cs, report.Effective.Status))
	}
	if report.Effective.ScopePath != "" {
		if report.Effective.Source == idstore.ExplainLevelOwnerBinding {
			fmt.Fprintf(w, "  Owner:    %s\n", report.Effective.ScopePath)
		} else {
			fmt.Fprintf(w, "  Path:     %s\n", report.Effective.ScopePath)
		}
	}
	if report.Effective.ConfigFile != "" {
		fmt.Fprintf(w, "  Config:   %s\n", report.Effective.ConfigFile)
	}

	fmt.Fprintf(w, "\n%s\n", cs.Bold("Precedence (highest to lowest)"))
	for i, lvl := range report.Precedence {
		marker := " "
		if lvl.Active {
			if isHealthyStatus(lvl.Status) {
				marker = cs.Green("*")
			} else {
				marker = cs.Yellow("*")
			}
		}
		fmt.Fprintf(w, "  %s %d. %-21s %s\n", marker, i+1, formatLevelLabel(lvl.Level)+":", formatLevelSummary(cs, lvl))
		if lvl.ScopePath != "" {
			if lvl.Level == idstore.ExplainLevelOwnerBinding {
				fmt.Fprintf(w, "                             owner: %s\n", lvl.ScopePath)
			} else {
				fmt.Fprintf(w, "                             path: %s\n", lvl.ScopePath)
			}
		}
		if lvl.ConfigFile != "" {
			fmt.Fprintf(w, "                             config: %s\n", lvl.ConfigFile)
		}
		for _, sh := range lvl.ShadowedScopes {
			acct := sh.Account
			if acct == "" {
				acct = sh.Status
			}
			fmt.Fprintf(w, "                             shadowed: %s (%s, %s)\n", sh.Identity, acct, sh.ScopePath)
		}
	}

	fmt.Fprintf(w, "\n%s\n", cs.Bold("Git credential configuration"))
	if !report.Git.Available {
		fmt.Fprintf(w, "  Status:    unavailable (%s)\n", report.Git.UnavailableReason)
	} else {
		if report.Git.AuthConfigIncluded {
			fmt.Fprintf(w, "  Include:   included (%s -> %s)\n", report.Git.AuthConfigIncludeOwner, report.Git.AuthConfigPath)
		} else {
			fmt.Fprintf(w, "  Include:   not included in global Git config (%s)\n", report.Git.AuthConfigPath)
		}

		if report.Git.EffectiveUsername != nil {
			u := report.Git.EffectiveUsername
			fmt.Fprintf(w, "  Username:  %s [%s] (%s)\n", cs.Bold(u.Value), u.Scope, u.Origin)
		} else if report.Effective.Source == idstore.ExplainLevelOwnerBinding && report.Git.UseHTTPPath != nil {
			fmt.Fprintln(w, "  Username:  selected via path (useHttpPath = true)")
		} else {
			fmt.Fprintln(w, "  Username:  none")
		}
		if report.Git.UseHTTPPath != nil {
			u := report.Git.UseHTTPPath
			fmt.Fprintf(w, "  HTTP path: %s [%s] (%s)\n", cs.Bold(u.Value), u.Scope, u.Origin)
		}

		if report.Git.UserName != nil {
			u := report.Git.UserName
			fmt.Fprintf(w, "  Git name:  %s [%s] (%s)\n", formatExplainGitAttributionValue(cs, u), u.Scope, u.Origin)
		}
		if report.Git.UserEmail != nil {
			u := report.Git.UserEmail
			fmt.Fprintf(w, "  Git email: %s [%s] (%s)\n", formatExplainGitAttributionValue(cs, u), u.Scope, u.Origin)
		}
		if report.Git.SSHCommand != nil {
			u := report.Git.SSHCommand
			fmt.Fprintf(w, "  SSH cmd:   %s [%s] (%s)\n", u.Value, u.Scope, u.Origin)
		}
		if report.Git.SSHVariant != nil {
			u := report.Git.SSHVariant
			fmt.Fprintf(w, "  SSH var:   %s [%s] (%s)\n", u.Value, u.Scope, u.Origin)
		}

		if len(report.Git.CredentialHelpers) == 0 {
			fmt.Fprintln(w, "  Helpers:   none")
		} else {
			fmt.Fprintln(w, "  Helpers:")
			for _, h := range report.Git.CredentialHelpers {
				fmt.Fprintf(w, "    - %s [%s] (%s)\n", h.Value, h.Scope, h.Origin)
			}
		}

		if len(report.Git.ConditionalHelpers) > 0 {
			fmt.Fprintln(w, "  Conditional helpers:")
			for _, h := range report.Git.ConditionalHelpers {
				fmt.Fprintf(w, "    - %s = %s [%s] (%s)\n", h.Key, h.Value, h.Scope, h.Origin)
			}
		}

		if len(report.Git.BlockingConflicts) == 0 {
			fmt.Fprintln(w, "  Conflicts: none")
		} else {
			fmt.Fprintln(w, "  Conflicts:")
			for _, c := range report.Git.BlockingConflicts {
				if strings.HasSuffix(c.Key, ".helper") {
					fmt.Fprintf(w, "    - [%s] %s = %s (%s): %s\n", c.Scope, c.Key, c.Value, c.Origin, c.Reason)
				} else {
					fmt.Fprintf(w, "    - [%s] %s = %q (%s): %s\n", c.Scope, c.Key, c.Value, c.Origin, c.Reason)
				}
			}
		}

		if len(report.Git.SSHRemotes) == 0 {
			fmt.Fprintln(w, "  SSH:       none")
		} else {
			fmt.Fprintln(w, "  SSH:")
			for _, r := range report.Git.SSHRemotes {
				if r.RoutedVia != "" {
					fmt.Fprintf(w, "    - %s (%s) (routed via %s)\n", r.Name, r.URL, r.RoutedVia)
				} else {
					fmt.Fprintf(w, "    - %s (%s)\n", r.Name, r.URL)
				}
			}
		}
	}

	if len(report.Warnings) > 0 {
		fmt.Fprintf(w, "\n%s\n", cs.Bold("Warnings"))
		for _, msg := range report.Warnings {
			fmt.Fprintf(w, "  %s %s\n", cs.WarningIcon(), msg)
		}
	}
}

func formatExplainScope(s idstore.ExplainScope) string {
	switch s.Kind {
	case string(idstore.ScopeRepository):
		if s.IsWorktree {
			return fmt.Sprintf("linked worktree (%s)", s.Path)
		}
		return fmt.Sprintf("repository (%s)", s.Path)
	case "bare_repository":
		return fmt.Sprintf("bare repository (%s; excluded from bindings)", s.Path)
	case "submodule":
		return fmt.Sprintf("submodule (%s; excluded from bindings)", s.Path)
	default:
		return fmt.Sprintf("directory (%s)", s.Path)
	}
}

func formatEffectiveSource(src string) string {
	switch src {
	case idstore.ExplainLevelEnvToken:
		return "environment token"
	case idstore.ExplainLevelInvocationOverride:
		return "invocation override"
	case idstore.ExplainLevelRepositoryBinding:
		return "repository binding"
	case idstore.ExplainLevelDirectoryBinding:
		return "directory binding"
	case idstore.ExplainLevelOwnerBinding:
		return "owner binding"
	case idstore.ExplainLevelActiveAccount:
		return "active account"
	case idstore.ExplainStatusError:
		return "error (fail closed)"
	default:
		return "none"
	}
}

func formatLevelLabel(level string) string {
	switch level {
	case idstore.ExplainLevelEnvToken:
		return "Environment token"
	case idstore.ExplainLevelInvocationOverride:
		return "Invocation override"
	case idstore.ExplainLevelRepositoryBinding:
		return "Repository binding"
	case idstore.ExplainLevelDirectoryBinding:
		return "Directory binding"
	case idstore.ExplainLevelOwnerBinding:
		return "Owner binding"
	case idstore.ExplainLevelActiveAccount:
		return "Active account"
	default:
		return level
	}
}

func formatLevelSummary(cs *iostreams.ColorScheme, lvl idstore.ExplainPrecedenceLevel) string {
	if !lvl.Present {
		if lvl.Detail != "" {
			return cs.Gray(lvl.Detail)
		}
		return cs.Gray("not set")
	}

	switch lvl.Level {
	case idstore.ExplainLevelEnvToken:
		return fmt.Sprintf("%s (%s)", cs.Bold(lvl.EnvVar), colorExplainStatus(cs, lvl.Status))
	case idstore.ExplainLevelInvocationOverride:
		summary := fmt.Sprintf("%s=%s (%s)", lvl.EnvVar, cs.Bold(lvl.Account), colorExplainStatus(cs, lvl.Status))
		if lvl.Detail != "" {
			summary += fmt.Sprintf(" [%s]", lvl.Detail)
		}
		return summary
	case idstore.ExplainLevelRepositoryBinding, idstore.ExplainLevelDirectoryBinding, idstore.ExplainLevelOwnerBinding:
		if lvl.Status == idstore.ExplainStatusError && lvl.Detail != "" {
			return fmt.Sprintf("%s (%s)", colorExplainStatus(cs, lvl.Status), lvl.Detail)
		}
		if lvl.Account != "" {
			return fmt.Sprintf("%s (account %s, %s)", cs.Bold(lvl.Identity), cs.Bold(lvl.Account), colorExplainStatus(cs, lvl.Status))
		}
		return fmt.Sprintf("%s (%s)", cs.Bold(lvl.Identity), colorExplainStatus(cs, lvl.Status))
	case idstore.ExplainLevelActiveAccount:
		if lvl.Account != "" {
			return fmt.Sprintf("%s (%s)", cs.Bold(lvl.Account), colorExplainStatus(cs, lvl.Status))
		}
		if lvl.Detail != "" {
			return fmt.Sprintf("%s (%s)", lvl.Detail, colorExplainStatus(cs, lvl.Status))
		}
		return colorExplainStatus(cs, lvl.Status)
	default:
		return lvl.Status
	}
}

func colorExplainStatus(cs *iostreams.ColorScheme, status string) string {
	switch status {
	case idstore.ExplainStatusLoggedIn, idstore.ExplainStatusEnvToken:
		return cs.Green(status)
	case idstore.ExplainStatusLoggedOut, idstore.ExplainStatusMissingIdentity:
		return cs.Yellow(status)
	case idstore.ExplainStatusError:
		return cs.Red(status)
	default:
		return cs.Gray(status)
	}
}

func isHealthyStatus(status string) bool {
	return status == idstore.ExplainStatusLoggedIn || status == idstore.ExplainStatusEnvToken
}

func formatExplainGitAttributionValue(cs *iostreams.ColorScheme, u *idstore.ExplainGitEntry) string {
	if u.Scope == "command" {
		return cs.Yellow("(redacted)")
	}
	if strings.TrimSpace(u.Value) == "" {
		return cs.Yellow("(empty)")
	}
	return cs.Bold(u.Value)
}
