package identity

import (
	"context"
	"fmt"
	"maps"
	"slices"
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

// NewScopeProvider creates a ScopeProvider backed by store, gitClient, and cwdFunc.
func NewScopeProvider(store *Store, gitClient *git.Client, cwdFunc func() (string, error)) *ScopeProvider {
	return &ScopeProvider{
		store:     store,
		gitClient: gitClient,
		cwdFunc:   cwdFunc,
	}
}

// BoundHosts returns the sorted unique hostnames present in the cached
// read-only snapshot of auth.gitconfig.
func (p *ScopeProvider) BoundHosts(ctx context.Context) ([]string, error) {
	snap, err := p.loadSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	hosts := map[string]struct{}{}
	for _, b := range snap.Bindings {
		hosts[b.Host] = struct{}{}
	}
	return slices.Sorted(maps.Keys(hosts)), nil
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
	if host == "" {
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
	if !hasHostBinding(snap.Bindings, normHost) {
		return authresolve.ScopeMatch{}, false, nil
	}

	cwdCanon, probe, err := p.resolveContext(ctx)
	if err != nil {
		return authresolve.ScopeMatch{}, false, err
	}

	matched, source := matchBinding(snap.Bindings, normHost, cwdCanon, probe)
	if matched == nil {
		return authresolve.ScopeMatch{}, false, nil
	}

	if idErr, failed := snap.IdentityErrs[matched.Identity]; failed {
		return authresolve.ScopeMatch{}, false, fmt.Errorf("loading bound identity %q for %s: %w", matched.Identity, matched.Path, idErr)
	}
	id := snap.Identities[matched.Identity]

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
	if err != nil || !hasHostBinding(bindings, normHost) {
		return false
	}
	canonTarget, err := CanonicalizeFSPath(targetDir)
	if err != nil {
		return false
	}
	probe, err := probeGitRepo(ctx, gitClient, canonTarget)
	if err != nil || !probe.inRepo {
		return false
	}
	matched, src := matchBinding(bindings, normHost, canonTarget, probe)
	if matched == nil {
		return false
	}
	if src == authresolve.SourceBindingRepository {
		return true
	}
	return pathDepth(isWindowsPlatform, matched.Path) > pathDepth(isWindowsPlatform, dirScopePath)
}

func hasHostBinding(bindings []Binding, normHost string) bool {
	for _, b := range bindings {
		if strings.EqualFold(b.Host, normHost) {
			return true
		}
	}
	return false
}

// matchBinding selects the highest-precedence binding for normHost in the
// given working context: repository binding > deepest directory binding.
// Bare repositories and submodules are excluded.
func matchBinding(bindings []Binding, normHost, cwdCanon string, probe rawRepoRevParse) (*Binding, authresolve.Source) {
	if probe.inRepo {
		if probe.isBare || probe.isModuleSubmodule {
			return nil, ""
		}
		for i := range bindings {
			b := &bindings[i]
			if strings.EqualFold(b.Host, normHost) && b.Kind == ScopeRepository && pathsEqual(isWindowsPlatform, b.Path, probe.commonDir) {
				return b, authresolve.SourceBindingRepository
			}
		}
		if probe.mainWorktreeRoot != "" {
			if dirBinding := matchDeepestDirectory(bindings, normHost, probe.mainWorktreeRoot); dirBinding != nil {
				return dirBinding, authresolve.SourceBindingDirectory
			}
		}
		return nil, ""
	}
	if dirBinding := matchDeepestDirectory(bindings, normHost, cwdCanon); dirBinding != nil {
		return dirBinding, authresolve.SourceBindingDirectory
	}
	return nil, ""
}

func matchDeepestDirectory(bindings []Binding, normHost, candidate string) *Binding {
	var best *Binding
	bestDepth := -1
	for i := range bindings {
		b := &bindings[i]
		if !strings.EqualFold(b.Host, normHost) || b.Kind != ScopeDirectory {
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
