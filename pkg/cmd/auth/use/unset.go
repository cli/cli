package use

import (
	"context"
	"errors"
	"fmt"

	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
)

func unsetRun(ctx context.Context, opts *UseOptions) error {
	flagHost := opts.Hostname

	store := opts.Store
	var (
		scopeKind idstore.ScopeKind
		scopePath string
	)
	if opts.Owner != "" {
		normOwner, err := idstore.NormalizeOwner(opts.Owner)
		if err != nil {
			return cmdutil.FlagErrorWrap(err)
		}
		scopeKind = idstore.ScopeOwner
		scopePath = normOwner
	} else if opts.Directory != "" {
		dirArg, err := resolveDirectoryArg(opts)
		if err != nil {
			return err
		}
		scopeKind = idstore.ScopeDirectory
		scopePath = dirArg
	} else {
		cwd, err := opts.Cwd()
		if err != nil {
			return err
		}
		repoScope, err := idstore.ResolveRepoScope(ctx, opts.GitClient, cwd)
		if err != nil {
			return err
		}
		scopeKind = idstore.ScopeRepository
		scopePath = repoScope.CommonDir
	}

	removed, err := store.UnsetBinding(ctx, scopeKind, scopePath, flagHost)
	if err != nil {
		if errors.Is(err, idstore.ErrBindingNotFound) {
			if flagHost != "" {
				return fmt.Errorf("no identity binding found for %s (%s) on %s", string(scopeKind), scopePath, flagHost)
			}
			return fmt.Errorf("no identity binding found for %s (%s)", string(scopeKind), scopePath)
		}
		return err
	}

	cs := opts.IO.ColorScheme()
	for _, b := range removed {
		fmt.Fprintf(opts.IO.ErrOut, "%s Removed %s binding (%s) for %s identity %s\n",
			cs.SuccessIcon(), string(b.Kind), b.Path, b.Host, cs.Bold(b.Identity))
	}
	return nil
}
