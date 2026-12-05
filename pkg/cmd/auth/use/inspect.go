package use

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/tableprinter"
	authshared "github.com/cli/cli/v2/pkg/cmd/auth/shared"
	"github.com/cli/cli/v2/pkg/cmdutil"
)

const (
	statusLoggedIn  = "logged in"
	statusLoggedOut = "logged out"
)

type bindingExport struct {
	Identity string `json:"identity"`
	Host     string `json:"host"`
	Account  string `json:"account"`
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	LoggedIn bool   `json:"loggedIn"`
}

func (e bindingExport) ExportData(fields []string) map[string]any {
	return cmdutil.StructExportData(e, fields)
}

func viewRun(ctx context.Context, opts *UseOptions) error {
	var flagHost string
	if opts.Hostname != "" {
		var err error
		flagHost, err = idstore.NormalizeHost(opts.Hostname)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	store := opts.Store()
	snap, err := store.LoadSnapshot(ctx)
	if err != nil {
		return err
	}

	hostSet := map[string]struct{}{}
	for _, b := range snap.Bindings {
		if flagHost != "" && !strings.EqualFold(b.Host, flagHost) {
			continue
		}
		hostSet[b.Host] = struct{}{}
	}
	hosts := make([]string, 0, len(hostSet))
	for h := range hostSet {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)

	rows := make([]bindingExport, 0, len(hosts))
	if len(hosts) > 0 {
		sp := idstore.NewScopeProvider(store, opts.GitClient, opts.Cwd)
		for _, host := range hosts {
			match, ok, err := sp.ResolveScope(ctx, host)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			rows = append(rows, bindingExport{
				Identity: match.Identity,
				Host:     match.Host,
				Account:  match.Account,
				Kind:     scopeKindFromSource(match.Source),
				Path:     match.ScopePath,
				LoggedIn: authshared.IsAccountLoggedIn(authCfg, match.Host, match.Account),
			})
		}
	}

	if opts.Exporter != nil {
		return opts.Exporter.Write(opts.IO, rows)
	}

	if len(rows) == 0 {
		if flagHost != "" {
			return cmdutil.NewNoResultsError(fmt.Sprintf("no identity bound for %s in this directory", flagHost))
		}
		return cmdutil.NewNoResultsError("no identity bound for this directory")
	}

	cs := opts.IO.ColorScheme()
	for i, row := range rows {
		if i > 0 {
			fmt.Fprintln(opts.IO.Out)
		}
		statusText := cs.Green(statusLoggedIn)
		if !row.LoggedIn {
			statusText = cs.Yellow(statusLoggedOut)
		}
		fmt.Fprintf(opts.IO.Out, "Identity: %s\n", cs.Bold(row.Identity))
		fmt.Fprintf(opts.IO.Out, "Host:     %s\n", row.Host)
		fmt.Fprintf(opts.IO.Out, "Account:  %s\n", row.Account)
		fmt.Fprintf(opts.IO.Out, "Status:   %s\n", statusText)
		fmt.Fprintf(opts.IO.Out, "Scope:    %s\n", row.Kind)
		if row.Kind == string(idstore.ScopeOwner) {
			fmt.Fprintf(opts.IO.Out, "Owner:    %s\n", row.Path)
		} else {
			fmt.Fprintf(opts.IO.Out, "Path:     %s\n", row.Path)
		}
		if !row.LoggedIn {
			var src authresolve.Source
			switch row.Kind {
			case string(idstore.ScopeRepository):
				src = authresolve.SourceRepository
			case string(idstore.ScopeDirectory):
				src = authresolve.SourceDirectory
			case string(idstore.ScopeOwner):
				src = authresolve.SourceOwner
			}
			fmt.Fprintf(opts.IO.ErrOut, "%s Account %s is not logged in on %s; run `gh auth login --hostname %s` or `%s`.\n",
				cs.WarningIcon(), cs.Bold(row.Account), row.Host, row.Host, authresolve.FormatUnsetCommand(src, row.Path, row.Host))
		}
	}

	return nil
}

func listRun(ctx context.Context, opts *UseOptions) error {
	var flagHost string
	if opts.Hostname != "" {
		var err error
		flagHost, err = idstore.NormalizeHost(opts.Hostname)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
	}

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	store := opts.Store()
	snap, err := store.LoadSnapshot(ctx)
	if err != nil {
		return err
	}

	rows := make([]bindingExport, 0, len(snap.Bindings))
	for _, b := range snap.Bindings {
		if flagHost != "" && !strings.EqualFold(b.Host, flagHost) {
			continue
		}
		id := snap.Identities[b.Identity]
		loggedIn := id.Account != "" && authshared.IsAccountLoggedIn(authCfg, b.Host, id.Account)
		rows = append(rows, bindingExport{
			Identity: b.Identity,
			Host:     b.Host,
			Account:  id.Account,
			Kind:     string(b.Kind),
			Path:     b.Path,
			LoggedIn: loggedIn,
		})
	}

	if len(rows) == 0 && opts.Exporter == nil {
		if flagHost != "" {
			return cmdutil.NewNoResultsError(fmt.Sprintf("no identity bindings found for %s", flagHost))
		}
		return cmdutil.NewNoResultsError("no identity bindings configured; run `gh auth use <name>` to bind an identity")
	}

	if err := opts.IO.StartPager(); err == nil {
		defer opts.IO.StopPager()
	} else {
		fmt.Fprintf(opts.IO.ErrOut, "failed to start pager: %v\n", err)
	}

	if opts.Exporter != nil {
		return opts.Exporter.Write(opts.IO, rows)
	}

	cs := opts.IO.ColorScheme()
	tp := tableprinter.New(opts.IO, tableprinter.WithHeader("IDENTITY", "HOST", "ACCOUNT", "SCOPE", "PATH", "STATUS"))
	for _, row := range rows {
		tp.AddField(row.Identity)
		tp.AddField(row.Host)
		tp.AddField(row.Account)
		tp.AddField(row.Kind)
		tp.AddField(row.Path)
		if row.LoggedIn {
			tp.AddField(statusLoggedIn, tableprinter.WithColor(cs.Green))
		} else {
			tp.AddField(statusLoggedOut, tableprinter.WithColor(cs.Yellow))
		}
		tp.EndRow()
	}

	return tp.Render()
}

func scopeKindFromSource(src authresolve.Source) string {
	switch src {
	case authresolve.SourceRepository:
		return string(idstore.ScopeRepository)
	case authresolve.SourceDirectory:
		return string(idstore.ScopeDirectory)
	case authresolve.SourceOwner:
		return string(idstore.ScopeOwner)
	default:
		return string(src)
	}
}
