package identity

import (
	"context"
	"fmt"
	"net/http"
	"os"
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

// ScopeProvider implements authresolve.ScopeProvider and
// authresolve.OwnerScopeProvider using `gh`'s Git-config-only binding store.
// When auth.gitconfig does not exist (or has no binding for the requested
// host), it returns immediately without spawning any git subprocess.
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

	remoteOwnersMu  sync.Mutex
	remoteOwners    map[string]cachedRemoteOwners
	sshRemoteOwners map[string]cachedRemoteOwners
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

// HasOwnerBindings reports read-only whether any persistent owner binding
// exists for host without spawning any git subprocesses.
func (p *ScopeProvider) HasOwnerBindings(host string) bool {
	if p == nil || p.store == nil || host == "" {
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

// ExtractRequestOwners extracts candidate repository/organization owners from
// an outgoing GitHub HTTP request without consuming req.Body.
func (p *ScopeProvider) ExtractRequestOwners(req *http.Request) ([]string, error) {
	return RequestOwners(req)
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
	return p.ResolveScopeForOwner(ctx, host, "")
}

// ResolveScopeForOwner resolves the highest-precedence persistent identity
// binding for host, optionally matching explicit owner when no repository or
// directory binding applies (repository > deepest directory > owner).
func (p *ScopeProvider) ResolveScopeForOwner(ctx context.Context, host, owner string) (authresolve.ScopeMatch, bool, error) {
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

	var (
		hostBindings  []Binding
		ownerBindings []Binding
		hasPathScope  bool
	)
	for _, b := range snap.Bindings {
		if !strings.EqualFold(b.Host, normHost) {
			continue
		}
		hostBindings = append(hostBindings, b)
		if b.Kind == ScopeOwner {
			ownerBindings = append(ownerBindings, b)
		} else {
			hasPathScope = true
		}
	}
	if len(hostBindings) == 0 {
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
	if hasPathScope || owner == "" {
		cwdCanon, probe, err = p.resolveContext(ctx)
		if err != nil {
			return authresolve.ScopeMatch{}, false, err
		}
		probed = true
	}

	if probed && hasPathScope {
		if probe.inRepo {
			// Exclude bare repositories (including bare-repo linked worktrees) and
			// standard /.git/modules/ submodules, matching Git's gitdir:**/.git rules.
			if !probe.isBare && !probe.isModuleSubmodule {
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
			}
		} else {
			// Outside a Git repository: deepest directory binding matching cwd.
			if dirBinding := matchDeepestDirectory(hostBindings, cwdCanon); dirBinding != nil {
				matched = dirBinding
				source = authresolve.SourceDirectory
			}
		}
	}

	// 3. Owner binding when no repository or directory binding matched.
	if matched == nil && len(ownerBindings) > 0 {
		if owner != "" {
			if normOwner, ownerErr := NormalizeOwner(owner); ownerErr == nil {
				for i := range ownerBindings {
					if strings.EqualFold(ownerBindings[i].Path, normOwner) {
						matched = &ownerBindings[i]
						source = authresolve.SourceOwner
						break
					}
				}
			}
		} else if probed && probe.inRepo {
			remoteOwners, remoteErr := p.repoHTTPSRemoteOwners(ctx, cwdCanon, normHost)
			if remoteErr != nil {
				return authresolve.ScopeMatch{}, false, remoteErr
			}
			var (
				matchedOwnerBindings []*Binding
				matchedOwnerNames    []string
				matchedIdentities    []string
			)
			addOwnerMatch := func(b *Binding) {
				matchedOwnerBindings = append(matchedOwnerBindings, b)
				if !slices.Contains(matchedOwnerNames, b.Path) {
					matchedOwnerNames = append(matchedOwnerNames, b.Path)
				}
				if !slices.Contains(matchedIdentities, b.Identity) {
					matchedIdentities = append(matchedIdentities, b.Identity)
				}
			}
			for _, ro := range remoteOwners {
				for i := range ownerBindings {
					b := &ownerBindings[i]
					if strings.EqualFold(b.Path, ro) {
						addOwnerMatch(b)
					}
				}
			}

			// For owner bindings whose identity opts into scoped SSH (SSHHost != ""),
			// also match SSH fetch remotes so `gh` matches Git's SSH hasconfig rules.
			var sshAliases []string
			hasSSHOwnerBinding := false
			for i := range ownerBindings {
				if id, ok := snap.Identities[ownerBindings[i].Identity]; ok && id.SSHHost != "" {
					hasSSHOwnerBinding = true
					if !slices.Contains(sshAliases, id.SSHHost) {
						sshAliases = append(sshAliases, id.SSHHost)
					}
				}
			}
			if hasSSHOwnerBinding {
				sshOwners, sshErr := p.repoSSHRemoteOwners(ctx, cwdCanon, normHost, sshAliases)
				if sshErr != nil {
					return authresolve.ScopeMatch{}, false, sshErr
				}
				for _, ro := range sshOwners {
					for i := range ownerBindings {
						b := &ownerBindings[i]
						id, ok := snap.Identities[b.Identity]
						if !ok || id.SSHHost == "" {
							continue
						}
						if strings.EqualFold(b.Path, ro) {
							addOwnerMatch(b)
						}
					}
				}
			}

			if len(matchedIdentities) > 1 {
				slices.Sort(matchedOwnerNames)
				slices.Sort(matchedIdentities)
				return authresolve.ScopeMatch{}, false, &authresolve.AmbiguousOwnerBindingError{
					Host:       normHost,
					Owners:     matchedOwnerNames,
					Identities: matchedIdentities,
				}
			}
			if len(matchedOwnerBindings) > 0 {
				matched = matchedOwnerBindings[0]
				source = authresolve.SourceOwner
			}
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

func (p *ScopeProvider) repoSSHRemoteOwners(ctx context.Context, cwdCanon, normHost string, extraAliases []string) ([]string, error) {
	cacheKey := normHost + "\x00" + strings.Join(extraAliases, "\x00")
	p.remoteOwnersMu.Lock()
	if cached, ok := p.sshRemoteOwners[cacheKey]; ok {
		p.remoteOwnersMu.Unlock()
		return cached.owners, cached.err
	}
	p.remoteOwnersMu.Unlock()

	owners, err := RepoSSHRemoteOwners(ctx, p.gitClient, cwdCanon, normHost, extraAliases, nil)

	p.remoteOwnersMu.Lock()
	if p.sshRemoteOwners == nil {
		p.sshRemoteOwners = map[string]cachedRemoteOwners{}
	}
	p.sshRemoteOwners[cacheKey] = cachedRemoteOwners{owners: owners, err: err}
	p.remoteOwnersMu.Unlock()

	return owners, err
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
