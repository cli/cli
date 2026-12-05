package identity

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
)

// ScopeProvider implements authresolve.ScopeProvider using gh's Git-config-only
// binding store. When auth.gitconfig does not exist (or has no binding for the
// requested host), it returns immediately without spawning any git subprocess.
type ScopeProvider struct {
	store     *Store
	gitClient *git.Client
	cwdFunc   func() (string, error)

	snapshotOnce sync.Once
	snapshot     StoreSnapshot
	snapshotErr  error

	repoOnce sync.Once
	cwdCanon string
	probe    rawRepoRevParse
	repoErr  error
}

// NewScopeProvider creates a ScopeProvider backed by store and gitClient.
// If cwdFunc is nil, os.Getwd is used.
func NewScopeProvider(store *Store, gitClient *git.Client, cwdFunc func() (string, error)) *ScopeProvider {
	if cwdFunc == nil {
		cwdFunc = os.Getwd
	}
	return &ScopeProvider{
		store:     store,
		gitClient: gitClient,
		cwdFunc:   cwdFunc,
	}
}

// ResolveScope resolves the highest-precedence persistent identity binding for
// host in the current working context:
//   - Inside a non-bare, non-submodule Git repository: repository binding
//     (matching the common Git directory, so linked worktrees inherit it) >
//     deepest directory binding matching the main repository root (when the
//     common Git directory is "<root>/.git").
//   - Bare repositories and submodules are excluded.
//   - Outside a Git repository: deepest directory binding matching cwd.
func (p *ScopeProvider) ResolveScope(ctx context.Context, host string) (authresolve.ScopeMatch, bool, error) {
	if p == nil || p.store == nil || host == "" {
		return authresolve.ScopeMatch{}, false, nil
	}
	normHost, err := NormalizeHost(host)
	if err != nil {
		// Unparseable hosts never match a persisted binding.
		return authresolve.ScopeMatch{}, false, nil //nolint:nilerr
	}

	snap, err := p.loadSnapshot(ctx)
	if err != nil {
		return authresolve.ScopeMatch{}, false, err
	}
	if len(snap.Bindings) == 0 {
		return authresolve.ScopeMatch{}, false, nil
	}

	var hostBindings []Binding
	for _, b := range snap.Bindings {
		if strings.EqualFold(b.Host, normHost) {
			hostBindings = append(hostBindings, b)
		}
	}
	if len(hostBindings) == 0 {
		return authresolve.ScopeMatch{}, false, nil
	}

	cwdCanon, probe, err := p.resolveContext(ctx)
	if err != nil {
		return authresolve.ScopeMatch{}, false, err
	}

	var matched *Binding
	var source authresolve.Source

	if probe.inRepo {
		// Exclude bare repositories (including bare-repo linked worktrees) and
		// standard /.git/modules/ submodules, matching Git's gitdir:**/.git rules.
		if probe.isBare || probe.isModuleSubmodule {
			return authresolve.ScopeMatch{}, false, nil
		}
		// 1. Repository/worktree binding matches common Git directory.
		for i := range hostBindings {
			b := &hostBindings[i]
			if b.Kind == ScopeRepository && pathsEqual(isWindowsPlatform, b.Path, probe.commonDir) {
				matched = b
				source = authresolve.SourceRepository
				break
			}
		}
		// 2. Otherwise deepest directory binding matching main repository root.
		if matched == nil && probe.mainWorktreeRoot != "" {
			if dirBinding := matchDeepestDirectory(hostBindings, probe.mainWorktreeRoot); dirBinding != nil {
				matched = dirBinding
				source = authresolve.SourceDirectory
			}
		}
	} else {
		// Outside a Git repository: deepest directory binding matching cwd.
		if dirBinding := matchDeepestDirectory(hostBindings, cwdCanon); dirBinding != nil {
			matched = dirBinding
			source = authresolve.SourceDirectory
		}
	}

	if matched == nil {
		return authresolve.ScopeMatch{}, false, nil
	}

	if idErr, failed := snap.IdentityErrs[matched.Identity]; failed {
		return authresolve.ScopeMatch{}, false, fmt.Errorf("loading bound identity %q for %s: %w", matched.Identity, matched.Path, idErr)
	}
	id, ok := snap.Identities[matched.Identity]
	if !ok {
		return authresolve.ScopeMatch{}, false, fmt.Errorf("loading bound identity %q for %s: %w", matched.Identity, matched.Path, ErrIdentityNotFound)
	}

	return authresolve.ScopeMatch{
		Identity:  id.Name,
		Host:      id.Host,
		Account:   id.Account,
		Source:    source,
		ScopePath: matched.Path,
	}, true, nil
}

func (p *ScopeProvider) loadSnapshot(_ context.Context) (StoreSnapshot, error) {
	p.snapshotOnce.Do(func() {
		p.snapshot, p.snapshotErr = p.store.LoadSnapshotReadOnly()
	})
	return p.snapshot, p.snapshotErr
}

func (p *ScopeProvider) resolveContext(ctx context.Context) (string, rawRepoRevParse, error) {
	p.repoOnce.Do(func() {
		cwd, err := p.cwdFunc()
		if err != nil {
			p.repoErr = err
			return
		}
		canon, err := CanonicalizeFSPath(cwd)
		if err != nil {
			p.repoErr = err
			return
		}
		p.cwdCanon = canon
		p.probe, p.repoErr = probeGitRepo(ctx, p.gitClient, canon)
	})
	return p.cwdCanon, p.probe, p.repoErr
}

// HasMoreSpecificBinding reports whether targetDir (a repository or worktree
// beneath dirScopePath) is already governed for host by a higher-precedence
// binding in bindings: either a repository binding on targetDir's repository
// or a directory binding strictly deeper than dirScopePath.
func HasMoreSpecificBinding(ctx context.Context, gitClient *git.Client, bindings []Binding, host, dirScopePath, targetDir string) bool {
	normHost, err := NormalizeHost(host)
	if err != nil || len(bindings) == 0 {
		return false
	}
	var hostBindings []Binding
	for _, b := range bindings {
		if strings.EqualFold(b.Host, normHost) {
			hostBindings = append(hostBindings, b)
		}
	}
	if len(hostBindings) == 0 {
		return false
	}
	canonTarget, err := CanonicalizeFSPath(targetDir)
	if err != nil {
		return false
	}
	probe, err := probeGitRepo(ctx, gitClient, canonTarget)
	if err != nil || !probe.inRepo || probe.isBare || probe.isModuleSubmodule {
		return false
	}
	for _, b := range hostBindings {
		if b.Kind == ScopeRepository && pathsEqual(isWindowsPlatform, b.Path, probe.commonDir) {
			return true
		}
	}
	if probe.mainWorktreeRoot == "" {
		return false
	}
	best := matchDeepestDirectory(hostBindings, probe.mainWorktreeRoot)
	if best == nil {
		return false
	}
	return pathDepth(isWindowsPlatform, best.Path) > pathDepth(isWindowsPlatform, dirScopePath)
}

func matchDeepestDirectory(bindings []Binding, candidate string) *Binding {
	var best *Binding
	bestDepth := -1
	for i := range bindings {
		b := &bindings[i]
		if b.Kind != ScopeDirectory {
			continue
		}
		if !pathIsWithin(isWindowsPlatform, candidate, b.Path) {
			continue
		}
		d := pathDepth(isWindowsPlatform, b.Path)
		if best == nil || d > bestDepth {
			best = b
			bestDepth = d
		}
	}
	return best
}
