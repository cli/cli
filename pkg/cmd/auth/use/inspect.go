package use

import (
	"context"
	"fmt"
	"strings"

	"github.com/cli/cli/v2/internal/authresolve"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/internal/tableprinter"
	"github.com/cli/cli/v2/pkg/cmdutil"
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
	flagHost := opts.Hostname

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	sp := idstore.NewScopeProvider(opts.Store, opts.GitClient, opts.Cwd)
	allHosts, err := sp.BoundHosts(ctx)
	if err != nil {
		return err
	}

	var hosts []string
	for _, h := range allHosts {
		if flagHost != "" && !strings.EqualFold(h, flagHost) {
			continue
		}
		hosts = append(hosts, h)
	}

	type viewRow struct {
		export bindingExport
		source authresolve.Source
	}
	rows := make([]viewRow, 0, len(hosts))
	for _, host := range hosts {
		match, ok, err := sp.ResolveScope(ctx, host)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		rows = append(rows, viewRow{
			export: bindingExport{
				Identity: match.Identity,
				Host:     match.Host,
				Account:  match.Account,
				Kind:     match.Source.ScopeLabel(),
				Path:     match.ScopePath,
				LoggedIn: authresolve.IsAccountLoggedIn(authCfg, match.Host, match.Account),
			},
			source: match.Source,
		})
	}

	if opts.Exporter != nil {
		exports := make([]bindingExport, len(rows))
		for i, r := range rows {
			exports[i] = r.export
		}
		return opts.Exporter.Write(opts.IO, exports)
	}

	if len(rows) == 0 {
		if flagHost != "" {
			return cmdutil.NewNoResultsError(fmt.Sprintf("no identity bound for %s in this directory", flagHost))
		}
		return cmdutil.NewNoResultsError("no identity bound for this directory")
	}

	cs := opts.IO.ColorScheme()
	for i, r := range rows {
		row := r.export
		if i > 0 {
			fmt.Fprintln(opts.IO.Out)
		}
		statusText := cs.Green(idstore.StatusLoggedIn)
		if !row.LoggedIn {
			statusText = cs.Yellow(idstore.StatusLoggedOut)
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
			fmt.Fprintf(opts.IO.ErrOut, "%s Account %s is not logged in on %[3]s; run `gh auth login --hostname %[3]s` or `%[4]s`.\n",
				cs.WarningIcon(), cs.Bold(row.Account), row.Host, authresolve.FormatUnsetCommand(r.source, row.Path, row.Host))
		}
	}

	return nil
}

func listRun(ctx context.Context, opts *UseOptions) error {
	flagHost := opts.Hostname

	cfg, err := opts.Config()
	if err != nil {
		return err
	}
	authCfg := cfg.Authentication()

	snap, err := opts.Store.LoadSnapshotReadOnly()
	if err != nil {
		return err
	}

	rows := make([]bindingExport, 0, len(snap.Bindings))
	for _, b := range snap.Bindings {
		if flagHost != "" && !strings.EqualFold(b.Host, flagHost) {
			continue
		}
		if idErr, failed := snap.IdentityErrs[b.Identity]; failed {
			return fmt.Errorf("loading bound identity %q for %s: %w", b.Identity, b.Path, idErr)
		}
		id := snap.Identities[b.Identity]
		loggedIn := id.Account != "" && authresolve.IsAccountLoggedIn(authCfg, b.Host, id.Account)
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
			tp.AddField(idstore.StatusLoggedIn, tableprinter.WithColor(cs.Green))
		} else {
			tp.AddField(idstore.StatusLoggedOut, tableprinter.WithColor(cs.Yellow))
		}
		tp.EndRow()
	}

	return tp.Render()
}
