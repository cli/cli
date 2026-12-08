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

type cachedRemoteOwners struct {
	owners []string
	err    error
}

// ScopeProvider implements authresolve.ScopeProvider using `gh`'s
// Git-config-only binding store. When auth.gitconfig does not exist (or has no
// binding for the requested host), it returns immediately without spawning any
// git subprocess.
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

	remoteOwnersMu sync.Mutex
	remoteOwners   map[string]cachedRemoteOwners
	fetchURLsOnce  sync.Once
	fetchURLs      []string
	fetchURLsErr   error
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

// HasOwnerBindings reports read-only whether any persistent owner binding
// exists for host without spawning any git subprocesses.
func (p *ScopeProvider) HasOwnerBindings(host string) bool {
	if host == "" {
		return false
	}
	normHost, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	snap, err := p.loadSnapshot(context.Background())
	if err != nil || len(snap.Bindings) == 0 {
		return false
	}
	for _, b := range snap.Bindings {
		if b.Kind == ScopeOwner && strings.EqualFold(b.Host, normHost) {
			return true
		}
	}
	return false
}

// ResolveScope resolves the highest-precedence persistent identity binding for
// host in the current working context:
//   - Inside a non-bare, non-submodule Git repository: repository binding
//     (matching the common Git directory, so linked worktrees inherit it) >
//     deepest directory binding matching the main repository root (when the
//     common Git directory is "<root>/.git") > unique matching HTTPS remote
//     owner binding.
//   - Bare repositories and submodules are excluded from cwd-based bindings.
//   - Outside a Git repository: deepest directory binding matching cwd.
func (p *ScopeProvider) ResolveScope(ctx context.Context, host string) (authresolve.ScopeMatch, bool, error) {
	return p.resolveScope(ctx, host, "", true)
}

// ResolvePathScope resolves only persistent repository and directory bindings
// for host, skipping owner bindings, remote-owner inference, and owner identity
// loading completely.
func (p *ScopeProvider) ResolvePathScope(ctx context.Context, host string) (authresolve.ScopeMatch, bool, error) {
	return p.resolveScope(ctx, host, "", false)
}

// ResolveScopeForOwner resolves the highest-precedence persistent identity
// binding for host, optionally matching explicit owner when no repository or
// directory binding applies (repository > deepest directory > owner).
func (p *ScopeProvider) ResolveScopeForOwner(ctx context.Context, host, owner string) (authresolve.ScopeMatch, bool, error) {
	return p.resolveScope(ctx, host, owner, true)
}

func (p *ScopeProvider) resolveScope(ctx context.Context, host, owner string, includeOwner bool) (authresolve.ScopeMatch, bool, error) {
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
	if len(snap.Bindings) == 0 {
		return authresolve.ScopeMatch{}, false, nil
	}

	var (
		ownerBindings []Binding
		hasPathScope  bool
	)
	for _, b := range snap.Bindings {
		if !strings.EqualFold(b.Host, normHost) {
			continue
		}
		if b.Kind == ScopeOwner {
			ownerBindings = append(ownerBindings, b)
		} else {
			hasPathScope = true
		}
	}
	if (!hasPathScope && len(ownerBindings) == 0) || (!includeOwner && !hasPathScope) {
		return authresolve.ScopeMatch{}, false, nil
	}

	var matched *Binding
	var source authresolve.Source

	// Fast path: when only owner bindings exist for host and an explicit owner
	// was supplied (for example from an HTTP request or Git credential path),
	// resolve directly in memory without spawning git.
	var (
		cwdCanon string
		probe    rawRepoRevParse
		probed   bool
	)
	if hasPathScope || (includeOwner && owner == "") {
		cwdCanon, probe, err = p.resolveContext(ctx)
		if err != nil {
			return authresolve.ScopeMatch{}, false, err
		}
		probed = true
	}

	if probed && hasPathScope {
		matched, source = matchBinding(snap.Bindings, normHost, cwdCanon, probe)
	}

	// 3. Owner binding when no repository or directory binding matched.
	if includeOwner && matched == nil && len(ownerBindings) > 0 {
		if owner != "" {
			if normOwner, ownerErr := NormalizeOwner(owner); ownerErr == nil {
				for i := range ownerBindings {
					if strings.EqualFold(ownerBindings[i].Path, normOwner) {
						matched = &ownerBindings[i]
						source = authresolve.SourceBindingOwner
						break
					}
				}
			}
		} else if probed && probe.inRepo {
			remoteOwners, remoteErr := p.repoHTTPSRemoteOwners(ctx, cwdCanon, normHost)
			if remoteErr != nil {
				return authresolve.ScopeMatch{}, false, remoteErr
			}
			var matchErr error
			matched, matchErr = matchUniqueOwnerBinding(ownerBindings, snap.Identities, normHost, remoteOwners, func() ([]string, error) {
				return p.repoFetchRemoteURLs(ctx, cwdCanon)
			})
			if matchErr != nil {
				return authresolve.ScopeMatch{}, false, matchErr
			}
			if matched != nil {
				source = authresolve.SourceBindingOwner
			}
		}
	}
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

func (p *ScopeProvider) repoHTTPSRemoteOwners(ctx context.Context, cwdCanon, normHost string) ([]string, error) {
	p.remoteOwnersMu.Lock()
	if cached, ok := p.remoteOwners[normHost]; ok {
		p.remoteOwnersMu.Unlock()
		return cached.owners, cached.err
	}
	p.remoteOwnersMu.Unlock()

	owners, err := RepoHTTPSRemoteOwners(ctx, p.gitClient, cwdCanon, normHost)

	p.remoteOwnersMu.Lock()
	if p.remoteOwners == nil {
		p.remoteOwners = map[string]cachedRemoteOwners{}
	}
	p.remoteOwners[normHost] = cachedRemoteOwners{owners: owners, err: err}
	p.remoteOwnersMu.Unlock()

	return owners, err
}

func (p *ScopeProvider) repoFetchRemoteURLs(ctx context.Context, cwdCanon string) ([]string, error) {
	p.fetchURLsOnce.Do(func() {
		p.fetchURLs, p.fetchURLsErr = readRepoFetchRemoteURLs(ctx, p.gitClient, cwdCanon)
	})
	return p.fetchURLs, p.fetchURLsErr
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

// matchUniqueOwnerBinding matches HTTPS remote owners and (for SSH-enabled
// identities) per-binding SSH fetch remote owners against ownerBindings on
// normHost. If matched bindings point to multiple distinct identities, it
// returns an *authresolve.AmbiguousOwnerBindingError.
func matchUniqueOwnerBinding(
	ownerBindings []Binding,
	identities map[string]Identity,
	normHost string,
	httpsOwners []string,
	fetchURLsFn func() ([]string, error),
) (*Binding, error) {
	var (
		matchedBindings []*Binding
		matchedOwners   []string
		matchedIDs      []string
	)
	addMatch := func(b *Binding) {
		matchedBindings = append(matchedBindings, b)
		if !slices.Contains(matchedOwners, b.Path) {
			matchedOwners = append(matchedOwners, b.Path)
		}
		if !slices.Contains(matchedIDs, b.Identity) {
			matchedIDs = append(matchedIDs, b.Identity)
		}
	}
	for _, owner := range httpsOwners {
		for i := range ownerBindings {
			b := &ownerBindings[i]
			if strings.EqualFold(b.Path, owner) {
				addMatch(b)
			}
		}
	}

	hasSSHOwnerBinding := false
	for i := range ownerBindings {
		if id, ok := identities[ownerBindings[i].Identity]; ok && id.SSHHost != "" {
			hasSSHOwnerBinding = true
			break
		}
	}
	if hasSSHOwnerBinding {
		fetchURLs, err := fetchURLsFn()
		if err != nil {
			return nil, err
		}
		for i := range ownerBindings {
			b := &ownerBindings[i]
			id, ok := identities[b.Identity]
			if !ok || id.SSHHost == "" {
				continue
			}
			sshOwners, sshErr := RepoSSHRemoteOwnersForURLs(fetchURLs, normHost, id.SSHHost)
			if sshErr != nil {
				return nil, sshErr
			}
			for _, ro := range sshOwners {
				if strings.EqualFold(b.Path, ro) {
					addMatch(b)
					break
				}
			}
		}
	}

	if len(matchedIDs) > 1 {
		slices.Sort(matchedOwners)
		slices.Sort(matchedIDs)
		return nil, &authresolve.AmbiguousOwnerBindingError{
			Host:       normHost,
			Owners:     matchedOwners,
			Identities: matchedIDs,
		}
	}
	if len(matchedBindings) == 0 {
		return nil, nil
	}
	return matchedBindings[0], nil
}
