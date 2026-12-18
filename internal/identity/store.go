package identity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/config"
)

const (
	identitiesSubdir  = "identities"
	attributionSubdir = "attribution"
	credentialsSubdir = "credentials"
	ownersSubdir      = "owners"
	sshSubdir         = "ssh"
	sshConfigFile     = "config.gitconfig"
	authConfigFile    = "auth.gitconfig"
	lockFileName      = "identities.lock"
	gitconfigSuffix   = ".gitconfig"
)

// StoreOptions configures a Git-config-only Store. Zero fields fall back to
// gh's standard ConfigDir and Git global configuration.
type StoreOptions struct {
	ConfigDir string
	GhPath    string
	GitClient *git.Client

	// GlobalGitConfig optionally overrides the global Git config file path
	// (useful in tests; when empty, global config lookup honors
	// GIT_CONFIG_GLOBAL and ~/.gitconfig natively).
	GlobalGitConfig string
}

// Store manages persistent Core HTTPS identities and scope bindings using
// Git-config-only storage under ConfigDir, synchronized with an internal/flock
// lock file anchored inside the canonical ConfigDir.
type Store struct {
	configDir            string
	ghPath               string
	gitClient            *git.Client
	globalGitConfig      string
	globalIncludeUpdater func(ctx context.Context, authPath string, present bool) error
}

// StoreSnapshot is a point-in-time consistent view of auth.gitconfig bindings
// and their referenced identities loaded together under the store lock.
type StoreSnapshot struct {
	Bindings     []Binding
	Identities   map[string]Identity
	IdentityErrs map[string]error
}

// ResetInspectResult describes managed multi-account artifacts found on disk
// and in global Git configuration before running Store.Reset.
type ResetInspectResult struct {
	IdentityFiles         []string
	MalformedIdentities   []string
	AttributionFiles      []string
	CredentialFiles       []string
	HasAuthConfig         bool
	BindingsCount         int
	BindingsParseable     bool
	GlobalIncludePresent  bool
	GlobalIncludeOrigins  []string
	GlobalIncludeCheckErr error
}

// HasAnything reports whether any managed identity file, attribution config,
// credential config, auth.gitconfig file, or global Git config include was found.
func (r ResetInspectResult) HasAnything() bool {
	return len(r.IdentityFiles) > 0 ||
		len(r.AttributionFiles) > 0 ||
		len(r.CredentialFiles) > 0 ||
		r.HasAuthConfig ||
		r.GlobalIncludePresent
}

// ResetResult summarizes managed multi-account artifacts removed by Store.Reset.
type ResetResult struct {
	RemovedIdentities       []string
	RemovedAttributionFiles []string
	RemovedCredentials      []string
	AuthConfigRemoved       bool
	BindingsRemoved         int
	BindingsParseable       bool
	GlobalIncludeRemoved    bool
}

// AnythingRemoved reports whether Reset removed at least one managed artifact
// or global Git config include.
func (r ResetResult) AnythingRemoved() bool {
	return len(r.RemovedIdentities) > 0 ||
		len(r.RemovedAttributionFiles) > 0 ||
		len(r.RemovedCredentials) > 0 ||
		r.AuthConfigRemoved ||
		r.GlobalIncludeRemoved
}

// NewStore creates a Store with the supplied options, canonicalizing ConfigDir
// once so the advisory lock and all managed files share the exact same physical
// root directory.
func NewStore(opts StoreOptions) *Store {
	cfgDir := opts.ConfigDir
	if cfgDir == "" {
		cfgDir = config.ConfigDir()
	}
	if canon, err := CanonicalizeFSPath(cfgDir); err == nil {
		cfgDir = filepath.FromSlash(canon)
	}
	return &Store{
		configDir:       cfgDir,
		ghPath:          normalizeGhPath(opts.GhPath),
		gitClient:       opts.GitClient,
		globalGitConfig: opts.GlobalGitConfig,
	}
}

// normalizeGhPath eliminates "." and ".." segments from ghPath's parent
// directory without dereferencing symlinks on the final binary (or directory
// symlinks after the last ".."). Paths without "." or ".." segments are
// returned untouched so symlinks such as /opt/homebrew/bin/gh and test stubs
// are preserved verbatim.
func normalizeGhPath(ghPath string) string {
	if ghPath == "" {
		return "gh"
	}
	if isWindowsPlatform {
		return normalizeWindowsGhPath(ghPath)
	}
	return normalizeUnixGhPath(ghPath)
}

func normalizeUnixGhPath(ghPath string) string {
	hasDot, hasDotDot := scanUnixDotSegments(ghPath)
	if !hasDot && !hasDotDot {
		return ghPath
	}
	// Use filepath.Split instead of filepath.Dir so lexical filepath.Clean
	// never collapses symlink/.. before EvalSymlinks runs.
	dir, base := filepath.Split(ghPath)
	if dir == "" || base == "" || base == "." || base == ".." {
		return ghPath
	}

	dirHasDot, dirHasDotDot := scanUnixDotSegments(dir)
	if !dirHasDot && !dirHasDotDot {
		return ghPath
	}

	// If dir has only "." segments and no "..", clean lexically without
	// EvalSymlinks so upgrade-stable directory symlinks (such as
	// /opt/homebrew/opt/gh/bin/./gh) stay intact.
	if !dirHasDotDot {
		if !filepath.IsAbs(dir) {
			wd, err := os.Getwd()
			if err != nil {
				return ghPath
			}
			dir = joinUnixWithoutClean(wd, dir)
		}
		return filepath.Join(filepath.Clean(dir), base)
	}

	// dir contains "..": split at the last ".." segment and run EvalSymlinks
	// only on the prefix through that "..", preserving any directory symlinks
	// after the last ".." as well as any symlink on base itself.
	prefix, suffix := splitUnixAtLastDotDot(dir)
	if !filepath.IsAbs(prefix) {
		wd, err := os.Getwd()
		if err != nil {
			return ghPath
		}
		prefix = joinUnixWithoutClean(wd, prefix)
	}
	resolvedPrefix, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		return ghPath
	}
	if !filepath.IsAbs(resolvedPrefix) {
		absPrefix, absErr := filepath.Abs(resolvedPrefix)
		if absErr != nil {
			return ghPath
		}
		resolvedPrefix = absPrefix
	}
	parts := make([]string, 0, 2+len(suffix))
	parts = append(parts, resolvedPrefix)
	parts = append(parts, suffix...)
	parts = append(parts, base)
	return filepath.Join(parts...)
}

func joinUnixWithoutClean(wd, rel string) string {
	if strings.HasSuffix(wd, "/") {
		return wd + rel
	}
	return wd + "/" + rel
}

func scanUnixDotSegments(p string) (hasDot, hasDotDot bool) {
	for seg := range strings.SplitSeq(p, "/") {
		switch seg {
		case ".":
			hasDot = true
		case "..":
			hasDotDot = true
		}
	}
	return hasDot, hasDotDot
}

func splitUnixAtLastDotDot(dir string) (prefix string, suffix []string) {
	segs := strings.Split(dir, "/")
	lastDotDot := -1
	for i, seg := range segs {
		if seg == ".." {
			lastDotDot = i
		}
	}
	if lastDotDot < 0 {
		return dir, nil
	}
	prefix = strings.Join(segs[:lastDotDot+1], "/")
	for _, seg := range segs[lastDotDot+1:] {
		if seg != "" && seg != "." {
			suffix = append(suffix, seg)
		}
	}
	return prefix, suffix
}

// normalizeWindowsGhPath resolves "." and ".." segments lexically via
// filepath.Abs (Win32 GetFullPathNameW), matching Windows path resolution
// without dereferencing symlinks and leaving malformed UNC/device paths
// untouched.
func normalizeWindowsGhPath(ghPath string) string {
	return normalizeWindowsGhPathWith(ghPath, filepath.VolumeName, filepath.Split, filepath.Abs, filepath.Join)
}

func normalizeWindowsGhPathWith(
	ghPath string,
	volumeName func(string) string,
	split func(string) (string, string),
	abs func(string) (string, error),
	join func(...string) string,
) string {
	if !hasWindowsDotSegment(ghPath, volumeName(ghPath)) {
		return ghPath
	}
	dir, base := split(ghPath)
	if dir == "" || base == "" || base == "." || base == ".." {
		return ghPath
	}
	if isMalformedWindowsUNCOrDevice(volumeName(dir), dir) {
		return ghPath
	}
	absDir, err := abs(dir)
	if err != nil {
		return ghPath
	}
	return join(absDir, base)
}

func isWindowsPathSep(b byte) bool {
	return b == '\\' || b == '/'
}

func isMalformedWindowsUNCOrDevice(vol, p string) bool {
	if vol != "" {
		return false
	}
	if len(p) >= 2 && isWindowsPathSep(p[0]) && isWindowsPathSep(p[1]) {
		return true
	}
	if len(p) >= 3 && isWindowsPathSep(p[0]) && p[1] == '?' && p[2] == '?' && (len(p) == 3 || isWindowsPathSep(p[3])) {
		return true
	}
	return false
}

func hasWindowsDotSegment(p, vol string) bool {
	rest := strings.TrimPrefix(p, vol)
	for seg := range strings.FieldsFuncSeq(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ConfigDir returns the root directory holding gh's managed Git config files.
func (s *Store) ConfigDir() string {
	return s.configDir
}

// AuthConfigPath returns the path to <configDir>/auth.gitconfig.
func (s *Store) AuthConfigPath() string {
	return filepath.Join(s.configDir, authConfigFile)
}

// IdentityPath returns the path to <configDir>/identities/<name>.gitconfig.
func (s *Store) IdentityPath(name string) string {
	return filepath.Join(s.configDir, identitiesSubdir, name+gitconfigSuffix)
}

// IdentityAttributionPath returns the path to
// <configDir>/identities/attribution/<name>.gitconfig, which holds ONLY [user]
// attribution lines for owner hasconfig: includes.
func (s *Store) IdentityAttributionPath(name string) string {
	return filepath.Join(s.configDir, identitiesSubdir, attributionSubdir, name+gitconfigSuffix)
}

// CredentialPath returns the path to <configDir>/credentials/<host>.gitconfig.
func (s *Store) CredentialPath(host string) string {
	return filepath.Join(s.configDir, credentialsSubdir, host+gitconfigSuffix)
}

// CredentialOwnerPath returns the path to
// <configDir>/credentials/owners/<host>.gitconfig, which is created only when
// at least one owner binding exists for host.
func (s *Store) CredentialOwnerPath(host string) string {
	return filepath.Join(s.configDir, credentialsSubdir, ownersSubdir, host+gitconfigSuffix)
}

// SSHConfigPath returns the path to <configDir>/credentials/ssh/config.gitconfig,
// isolated in its own subdirectory so it can never collide with a host named
// "ssh", and created only when at least one active binding references an
// identity with SSHHost set.
func (s *Store) SSHConfigPath() string {
	return filepath.Join(s.configDir, credentialsSubdir, sshSubdir, sshConfigFile)
}

func (s *Store) canonicalManagedPath(p string) string {
	if canon, err := CanonicalizeFSPath(p); err == nil {
		return canon
	}
	return normalizeGitPath(isWindowsPlatform, p)
}

// lockPath anchors the advisory lock inside the canonical store directory so
// processes sharing GH_CONFIG_DIR serialize regardless of XDG_STATE_HOME.
func (s *Store) lockPath() string {
	return filepath.Join(s.configDir, lockFileName)
}

// ManagedFilePaths returns canonicalized paths of all `gh`-managed Git config
// files currently on disk (auth.gitconfig, identities/*.gitconfig,
// identities/attribution/*.gitconfig, credentials/*.gitconfig,
// credentials/owners/*.gitconfig, and credentials/ssh/config.gitconfig), plus
// auth.gitconfig itself even if not yet created.
func (s *Store) ManagedFilePaths() []string {
	var paths []string
	add := func(p string) {
		if canon, err := CanonicalizeFSPath(p); err == nil {
			paths = append(paths, canon)
		}
	}
	add(s.AuthConfigPath())
	for _, subdirs := range [][]string{
		{identitiesSubdir},
		{identitiesSubdir, attributionSubdir},
		{credentialsSubdir},
		{credentialsSubdir, ownersSubdir},
		{credentialsSubdir, sshSubdir},
	} {
		entries, ok, err := readRealManagedDirChain(s.configDir, subdirs...)
		if err != nil || !ok {
			continue
		}
		dir := filepath.Join(append([]string{s.configDir}, subdirs...)...)
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
				continue
			}
			add(filepath.Join(dir, e.Name()))
		}
	}
	return paths
}

// IsManagedOrigin reports whether originFile refers to a file owned by this
// Store (auth.gitconfig, identities/*.gitconfig, or credentials/*.gitconfig).
func (s *Store) IsManagedOrigin(originFile string) bool {
	if originFile == "" {
		return false
	}
	canonOrigin, err := CanonicalizeFSPath(originFile)
	if err != nil {
		return false
	}
	for _, p := range s.ManagedFilePaths() {
		if pathsEqual(isWindowsPlatform, canonOrigin, p) {
			return true
		}
	}
	for _, sub := range []string{identitiesSubdir, credentialsSubdir} {
		if canonDir, err := CanonicalizeFSPath(filepath.Join(s.configDir, sub)); err == nil {
			if pathIsWithin(isWindowsPlatform, canonOrigin, canonDir) {
				return true
			}
		}
	}
	return false
}

// LoadSnapshot reads auth.gitconfig and all referenced identities together
// under the store lock so ScopeProvider observes one consistent generation.
// When neither auth.gitconfig nor the store lock file exists, it returns an
// empty snapshot after lock-free os.Stat checks without spawning git.
func (s *Store) LoadSnapshot(ctx context.Context) (StoreSnapshot, error) {
	_, authErr := os.Stat(s.AuthConfigPath())
	if authErr != nil && !os.IsNotExist(authErr) {
		return StoreSnapshot{}, authErr
	}
	if os.IsNotExist(authErr) {
		// If the store has never been initialized (no lock file either), return
		// immediately without creating or acquiring a lock file.
		if _, lockErr := os.Stat(s.lockPath()); os.IsNotExist(lockErr) {
			return StoreSnapshot{}, nil
		}
	}

	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return StoreSnapshot{}, err
	}
	defer unlock()

	bindings, err := s.ListBindings()
	if err != nil {
		return StoreSnapshot{}, err
	}
	if len(bindings) == 0 {
		return StoreSnapshot{}, nil
	}
	return s.populateSnapshotIdentities(bindings), nil
}

// LoadSnapshotReadOnly reads auth.gitconfig and all referenced identities
// without creating or opening identities.lock for writing, so read-only
// resolution works on clean or read-only config directories. Because
// auth.gitconfig and identities/*.gitconfig are published via atomic rename, it
// re-reads auth.gitconfig after loading referenced identities and retries
// briefly if auth.gitconfig changed concurrently.
func (s *Store) LoadSnapshotReadOnly() (StoreSnapshot, error) {
	const maxAttempts = 3
	authPath := s.AuthConfigPath()
	for range maxAttempts {
		before, err := os.ReadFile(authPath)
		if os.IsNotExist(err) {
			return StoreSnapshot{}, nil
		}
		if err != nil {
			return StoreSnapshot{}, fmt.Errorf("reading %s: %w", authConfigFile, err)
		}

		bindings, err := parseAuthConfigBindings(isWindowsPlatform, before)
		if err != nil {
			return StoreSnapshot{}, fmt.Errorf("parsing %s: %w", authConfigFile, err)
		}
		snap := s.populateSnapshotIdentities(bindings)

		after, err := os.ReadFile(authPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return StoreSnapshot{}, fmt.Errorf("re-reading %s: %w", authConfigFile, err)
		}
		if bytes.Equal(before, after) {
			if len(snap.Bindings) == 0 {
				return StoreSnapshot{}, nil
			}
			return snap, nil
		}
	}
	return StoreSnapshot{}, fmt.Errorf("reading %s: concurrent update did not stabilize", authConfigFile)
}

func (s *Store) populateSnapshotIdentities(bindings []Binding) StoreSnapshot {
	snap := StoreSnapshot{
		Bindings:     bindings,
		Identities:   make(map[string]Identity, len(bindings)),
		IdentityErrs: map[string]error{},
	}
	for _, b := range bindings {
		if _, loaded := snap.Identities[b.Identity]; loaded {
			continue
		}
		if _, failed := snap.IdentityErrs[b.Identity]; failed {
			continue
		}
		id, idErr := s.GetIdentity(b.Identity)
		if idErr != nil {
			snap.IdentityErrs[b.Identity] = idErr
			continue
		}
		snap.Identities[b.Identity] = id
	}
	return snap
}

// ListIdentities returns all saved identities sorted by name.
func (s *Store) ListIdentities() ([]Identity, error) {
	dir := filepath.Join(s.configDir, identitiesSubdir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading identities directory: %w", err)
	}
	var ids []Identity
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading identity %q: %w", e.Name(), err)
		}
		id, err := parseIdentityConfig(data)
		if err != nil {
			return nil, fmt.Errorf("parsing identity %q: %w", e.Name(), err)
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return ids[i].Name < ids[j].Name
	})
	return ids, nil
}

// GetIdentity loads the saved identity named name, returning
// ErrIdentityNotFound if no identity with that name exists.
func (s *Store) GetIdentity(name string) (Identity, error) {
	if err := ValidateName(name); err != nil {
		return Identity{}, err
	}
	data, err := os.ReadFile(s.IdentityPath(name))
	if os.IsNotExist(err) {
		return Identity{}, fmt.Errorf("%w: %s", ErrIdentityNotFound, name)
	}
	if err != nil {
		return Identity{}, fmt.Errorf("reading identity %q: %w", name, err)
	}
	id, err := parseIdentityConfig(data)
	if err != nil {
		return Identity{}, fmt.Errorf("parsing identity %q: %w", name, err)
	}
	if id.Name != name {
		// On case-insensitive filesystems, reading "Work" could open "work.gitconfig".
		return Identity{}, fmt.Errorf("%w: %s", ErrIdentityNotFound, name)
	}
	return id, nil
}

// ListBindings returns all persistent scope bindings from auth.gitconfig in
// ascending precedence order (shallowest directory -> deepest directory ->
// repository).
func (s *Store) ListBindings() ([]Binding, error) {
	data, err := os.ReadFile(s.AuthConfigPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading auth.gitconfig: %w", err)
	}
	return parseAuthConfigBindings(isWindowsPlatform, data)
}

// BindingsForIdentity returns all bindings currently referencing name.
func (s *Store) BindingsForIdentity(name string) ([]Binding, error) {
	bindings, err := s.ListBindings()
	if err != nil {
		return nil, err
	}
	var matched []Binding
	for _, b := range bindings {
		if b.Identity == name {
			matched = append(matched, b)
		}
	}
	return matched, nil
}

// CreateIdentity persists a new identity under identities/<name>.gitconfig
// (plus identities/attribution/<name>.gitconfig when Git attribution is set).
func (s *Store) CreateIdentity(ctx context.Context, id Identity) (Identity, error) {
	normalized, err := normalizeAndValidateIdentity(id)
	if err != nil {
		return Identity{}, err
	}
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return Identity{}, err
	}
	defer unlock()

	if err := s.ensureIdentityDoesNotExist(normalized.Name); err != nil {
		return Identity{}, err
	}
	if err := s.checkIdentityPathsNotSymlink(normalized.Name); err != nil {
		return Identity{}, err
	}
	if err := writeFileAtomic(s.IdentityPath(normalized.Name), renderIdentityConfig(normalized), 0o600); err != nil {
		return Identity{}, fmt.Errorf("writing identity %q: %w", normalized.Name, err)
	}
	if err := s.syncIdentityAttributionLocked(normalized); err != nil {
		_ = os.Remove(s.IdentityPath(normalized.Name))
		return Identity{}, fmt.Errorf("writing attribution config for identity %q: %w", normalized.Name, err)
	}
	return normalized, nil
}

// UpdateIdentity atomically updates mutable optional fields (such as GitName,
// GitEmail, and SSHHost) on an existing identity under the store lock. Name,
// Host, and Account remain strictly immutable; attempting to change them inside
// mutate returns an error without writing to disk. When SSHHost changes on a
// currently bound identity, auth.gitconfig and credentials/ssh/config.gitconfig
// are re-committed atomically under the same lock with rollback on failure.
func (s *Store) UpdateIdentity(ctx context.Context, name string, mutate func(*Identity) error) (Identity, error) {
	if err := ValidateName(name); err != nil {
		return Identity{}, err
	}
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return Identity{}, err
	}
	defer unlock()

	if err := s.checkIdentityPathsNotSymlink(name); err != nil {
		return Identity{}, err
	}

	current, err := s.GetIdentity(name)
	if err != nil {
		return Identity{}, err
	}

	updated := current
	if err := mutate(&updated); err != nil {
		return Identity{}, err
	}
	if updated.Name != current.Name || updated.Host != current.Host || updated.Account != current.Account {
		return Identity{}, errors.New("identity name, host, and account are immutable")
	}

	normalized, err := normalizeAndValidateIdentity(updated)
	if err != nil {
		return Identity{}, err
	}

	sshChanged := current.SSHHost != normalized.SSHHost
	var bindings []Binding
	if normalized.GitName != "" || normalized.GitEmail != "" || sshChanged {
		var bindErr error
		bindings, bindErr = s.ListBindings()
		if bindErr != nil {
			return Identity{}, bindErr
		}
		if normalized.GitName != "" || normalized.GitEmail != "" {
			if err := s.validateCrossHostAttributionForEditLocked(bindings, normalized); err != nil {
				return Identity{}, err
			}
		}
	}

	idSnap, err := captureSnapshot(s.IdentityPath(normalized.Name))
	if err != nil {
		return Identity{}, err
	}
	attrSnap, err := captureSnapshot(s.IdentityAttributionPath(normalized.Name))
	if err != nil {
		return Identity{}, err
	}
	if err := writeFileAtomic(s.IdentityPath(normalized.Name), renderIdentityConfig(normalized), 0o600); err != nil {
		return Identity{}, fmt.Errorf("writing identity %q: %w", normalized.Name, err)
	}
	if err := s.syncIdentityAttributionLocked(normalized); err != nil {
		return Identity{}, errors.Join(fmt.Errorf("updating attribution config for identity %q: %w", normalized.Name, err), restoreSnapshots([]fileSnapshot{idSnap}))
	}

	if sshChanged {
		hasBoundRef := slices.ContainsFunc(bindings, func(b Binding) bool {
			return b.Identity == normalized.Name
		})
		if hasBoundRef {
			if err := s.commitBindingsLocked(ctx, bindings, []fileSnapshot{idSnap, attrSnap}); err != nil {
				return Identity{}, err
			}
		}
	}
	return normalized, nil
}

// FindSSHHostCollisions returns saved identities that share candidate.SSHHost
// (case-insensitively) for a different (Host, Account) pair.
func FindSSHHostCollisions(identities []Identity, candidate Identity) []Identity {
	if candidate.SSHHost == "" {
		return nil
	}
	var collisions []Identity
	for _, other := range identities {
		if other.Name == candidate.Name || other.SSHHost == "" {
			continue
		}
		if !strings.EqualFold(other.SSHHost, candidate.SSHHost) {
			continue
		}
		if strings.EqualFold(other.Host, candidate.Host) && strings.EqualFold(other.Account, candidate.Account) {
			continue
		}
		collisions = append(collisions, other)
	}
	sort.Slice(collisions, func(i, j int) bool {
		return collisions[i].Name < collisions[j].Name
	})
	return collisions
}

// FindSSHHostCollisions lists identities in s that collide on candidate.SSHHost
// for a different (Host, Account) pair.
func (s *Store) FindSSHHostCollisions(candidate Identity) ([]Identity, error) {
	if candidate.SSHHost == "" {
		return nil, nil
	}
	all, err := s.ListIdentities()
	if err != nil {
		return nil, err
	}
	return FindSSHHostCollisions(all, candidate), nil
}

func (s *Store) checkIdentityPathsNotSymlink(name string) error {
	for _, p := range []string{
		filepath.Join(s.configDir, identitiesSubdir),
		filepath.Join(s.configDir, identitiesSubdir, attributionSubdir),
		s.IdentityPath(name),
		s.IdentityAttributionPath(name),
	} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to edit identity %q: %s is a symbolic link", name, p)
		}
	}
	return nil
}

func (s *Store) syncIdentityAttributionLocked(id Identity) error {
	if err := ensureNoSymlinkChain(s.configDir, identitiesSubdir, attributionSubdir); err != nil {
		return err
	}
	attrPath := s.IdentityAttributionPath(id.Name)
	data := renderIdentityAttributionConfig(id)
	if len(data) == 0 {
		if info, err := os.Lstat(attrPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symbolic link", attrPath)
			}
			if err := os.Remove(attrPath); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if ok, err := isRealManagedDirChain(s.configDir, identitiesSubdir, attributionSubdir); err == nil && ok {
			return removeDirIfEmpty(filepath.Join(s.configDir, identitiesSubdir, attributionSubdir))
		}
		return nil
	}
	return writeFileAtomic(attrPath, data, 0o600)
}

// InspectReset inspects managed multi-account files and global Git config
// includes read-only without acquiring identities.lock or creating files. It
// tolerates malformed identity or auth.gitconfig files so `gh auth identity
// reset` can still summarize and recover broken configurations, and refuses to
// follow symlinks for managed directories or entries.
func (s *Store) InspectReset(ctx context.Context) (ResetInspectResult, error) {
	var res ResetInspectResult

	idDir := filepath.Join(s.configDir, identitiesSubdir)
	if entries, ok, err := readRealManagedDirChain(s.configDir, identitiesSubdir); err != nil {
		return ResetInspectResult{}, fmt.Errorf("reading identities directory: %w", err)
	} else if ok {
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), gitconfigSuffix)
			res.IdentityFiles = append(res.IdentityFiles, stem)
			data, readErr := os.ReadFile(filepath.Join(idDir, e.Name()))
			if readErr != nil {
				res.MalformedIdentities = append(res.MalformedIdentities, stem)
				continue
			}
			if _, parseErr := parseIdentityConfig(data); parseErr != nil {
				res.MalformedIdentities = append(res.MalformedIdentities, stem)
			}
		}
		sort.Strings(res.IdentityFiles)
		sort.Strings(res.MalformedIdentities)

		if attrEntries, attrOK, attrErr := readRealManagedDirChain(s.configDir, identitiesSubdir, attributionSubdir); attrErr != nil {
			return ResetInspectResult{}, fmt.Errorf("reading identity attribution directory: %w", attrErr)
		} else if attrOK {
			for _, e := range attrEntries {
				if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
					continue
				}
				res.AttributionFiles = append(res.AttributionFiles, strings.TrimSuffix(e.Name(), gitconfigSuffix))
			}
			sort.Strings(res.AttributionFiles)
		}
	}

	if entries, ok, err := readRealManagedDirChain(s.configDir, credentialsSubdir); err != nil {
		return ResetInspectResult{}, fmt.Errorf("reading credentials directory: %w", err)
	} else if ok {
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
				continue
			}
			res.CredentialFiles = append(res.CredentialFiles, e.Name())
		}
		if ownerEntries, ownerOK, ownerErr := readRealManagedDirChain(s.configDir, credentialsSubdir, ownersSubdir); ownerErr != nil {
			return ResetInspectResult{}, fmt.Errorf("reading owner credentials directory: %w", ownerErr)
		} else if ownerOK {
			for _, e := range ownerEntries {
				if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
					continue
				}
				res.CredentialFiles = append(res.CredentialFiles, ownersSubdir+"/"+e.Name())
			}
		}
		if sshEntries, sshOK, sshErr := readRealManagedDirChain(s.configDir, credentialsSubdir, sshSubdir); sshErr != nil {
			return ResetInspectResult{}, fmt.Errorf("reading scoped SSH config directory: %w", sshErr)
		} else if sshOK {
			for _, e := range sshEntries {
				if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
					continue
				}
				res.CredentialFiles = append(res.CredentialFiles, sshSubdir+"/"+e.Name())
			}
		}
		sort.Strings(res.CredentialFiles)
	}

	if _, err := os.Lstat(s.AuthConfigPath()); err == nil {
		res.HasAuthConfig = true
		if data, readErr := os.ReadFile(s.AuthConfigPath()); readErr == nil {
			if bindings, parseErr := parseAuthConfigBindings(isWindowsPlatform, data); parseErr == nil {
				res.BindingsCount = len(bindings)
				res.BindingsParseable = true
			}
		}
	} else if !os.IsNotExist(err) {
		return ResetInspectResult{}, fmt.Errorf("inspecting %s: %w", authConfigFile, err)
	} else {
		res.BindingsParseable = true
	}

	authCanon := s.canonicalManagedPath(s.AuthConfigPath())
	state, err := s.inspectGlobalIncludeState(ctx, authCanon)
	if err != nil {
		res.GlobalIncludeCheckErr = err
	} else if state.matchCount > 0 {
		res.GlobalIncludePresent = true
		res.GlobalIncludeOrigins = slices.Sorted(maps.Keys(state.matchedByOrigin))
	}

	return res, nil
}

// Reset removes all `gh`-managed multi-account state under the store lock:
// first removing the managed [include] entry from global Git config (using
// Git's `<target>.lock` safe rewrite), then removing auth.gitconfig, all
// regular `.gitconfig` files in real identities/ and credentials/ directories,
// and empty real identities/ and credentials/ directories. It tolerates
// corrupted or unparseable managed files, never follows symlinks outside the
// store, and never deletes unrelated user files, hosts.yml, or saved tokens.
func (s *Store) Reset(ctx context.Context) (ResetResult, error) {
	authCanon := s.canonicalManagedPath(s.AuthConfigPath())

	// Keep the lock-free fast path ONLY for a true no-op: no managed artifacts,
	// no managed global include, and no empty managed directories to clean up.
	inspect, err := s.InspectReset(ctx)
	if err != nil {
		return ResetResult{}, err
	}
	if !inspect.HasAnything() && inspect.GlobalIncludeCheckErr == nil {
		if _, idErr := os.Lstat(filepath.Join(s.configDir, identitiesSubdir)); os.IsNotExist(idErr) {
			if _, credErr := os.Lstat(filepath.Join(s.configDir, credentialsSubdir)); os.IsNotExist(credErr) {
				return ResetResult{}, nil
			}
		}
	}

	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return ResetResult{}, err
	}
	defer unlock()

	var result ResetResult

	// 1. Remove the managed global Git config include FIRST under identities.lock
	// so concurrent `gh auth use` processes serialize cleanly and concurrent Git
	// commands stop reading auth.gitconfig before managed files are removed.
	_, globalChanged, err := s.updateGlobalInclude(ctx, authCanon, false)
	if err != nil {
		return ResetResult{}, fmt.Errorf("updating global Git configuration: %w", err)
	}
	result.GlobalIncludeRemoved = globalChanged

	// 2. Remove auth.gitconfig (recording parseable binding count best-effort).
	if _, statErr := os.Lstat(s.AuthConfigPath()); statErr == nil {
		if data, readErr := os.ReadFile(s.AuthConfigPath()); readErr == nil {
			if bindings, parseErr := parseAuthConfigBindings(isWindowsPlatform, data); parseErr == nil {
				result.BindingsRemoved = len(bindings)
				result.BindingsParseable = true
			}
		}
		if err := os.Remove(s.AuthConfigPath()); err != nil && !os.IsNotExist(err) {
			return ResetResult{}, fmt.Errorf("removing %s: %w", authConfigFile, err)
		}
		result.AuthConfigRemoved = true
	} else if !os.IsNotExist(statErr) {
		return ResetResult{}, fmt.Errorf("inspecting %s: %w", authConfigFile, statErr)
	} else {
		result.BindingsParseable = true
	}

	// 3. Remove regular managed .gitconfig files inside real identities/,
	// identities/attribution/, credentials/, and credentials/owners/
	// directories (verifying every parent segment with os.Lstat so symlinks are
	// never followed).
	idDir := filepath.Join(s.configDir, identitiesSubdir)
	attrDir := filepath.Join(idDir, attributionSubdir)
	removedAttrFiles, err := removeManagedGitconfigFilesChain(s.configDir, identitiesSubdir, attributionSubdir)
	if err != nil {
		return ResetResult{}, fmt.Errorf("removing identity attribution configs: %w", err)
	}
	for _, fileName := range removedAttrFiles {
		result.RemovedAttributionFiles = append(result.RemovedAttributionFiles, strings.TrimSuffix(fileName, gitconfigSuffix))
	}
	sort.Strings(result.RemovedAttributionFiles)

	removedIDs, err := removeManagedGitconfigFilesChain(s.configDir, identitiesSubdir)
	if err != nil {
		return ResetResult{}, fmt.Errorf("removing identities: %w", err)
	}
	for _, fileName := range removedIDs {
		result.RemovedIdentities = append(result.RemovedIdentities, strings.TrimSuffix(fileName, gitconfigSuffix))
	}
	sort.Strings(result.RemovedIdentities)

	credDir := filepath.Join(s.configDir, credentialsSubdir)
	ownerCredDir := filepath.Join(credDir, ownersSubdir)
	sshCredDir := filepath.Join(credDir, sshSubdir)
	removedCreds, err := removeManagedGitconfigFilesChain(s.configDir, credentialsSubdir)
	if err != nil {
		return ResetResult{}, fmt.Errorf("removing credentials: %w", err)
	}
	removedOwnerCreds, err := removeManagedGitconfigFilesChain(s.configDir, credentialsSubdir, ownersSubdir)
	if err != nil {
		return ResetResult{}, fmt.Errorf("removing owner credentials: %w", err)
	}
	for _, fileName := range removedOwnerCreds {
		removedCreds = append(removedCreds, ownersSubdir+"/"+fileName)
	}
	removedSSHCreds, err := removeManagedGitconfigFilesChain(s.configDir, credentialsSubdir, sshSubdir)
	if err != nil {
		return ResetResult{}, fmt.Errorf("removing scoped SSH configs: %w", err)
	}
	for _, fileName := range removedSSHCreds {
		removedCreds = append(removedCreds, sshSubdir+"/"+fileName)
	}
	result.RemovedCredentials = removedCreds
	sort.Strings(result.RemovedCredentials)

	// 4. Remove empty real subdirectories before parent directories (verifying
	// parent chains so symlinked parents are never traversed and directories
	// containing unrelated user files are preserved).
	if ok, err := isRealManagedDirChain(s.configDir, identitiesSubdir, attributionSubdir); err != nil {
		return ResetResult{}, err
	} else if ok {
		if err := removeDirIfEmpty(attrDir); err != nil {
			return ResetResult{}, err
		}
	}
	if err := removeDirIfEmpty(idDir); err != nil {
		return ResetResult{}, err
	}
	if ok, err := isRealManagedDirChain(s.configDir, credentialsSubdir, ownersSubdir); err != nil {
		return ResetResult{}, err
	} else if ok {
		if err := removeDirIfEmpty(ownerCredDir); err != nil {
			return ResetResult{}, err
		}
	}
	if ok, err := isRealManagedDirChain(s.configDir, credentialsSubdir, sshSubdir); err != nil {
		return ResetResult{}, err
	} else if ok {
		if err := removeDirIfEmpty(sshCredDir); err != nil {
			return ResetResult{}, err
		}
	}
	if err := removeDirIfEmpty(credDir); err != nil {
		return ResetResult{}, err
	}

	return result, nil
}

// isRealManagedDirChain reports whether every path segment in subdirs beneath
// base exists as a real directory (not a symbolic link).
func isRealManagedDirChain(base string, subdirs ...string) (bool, error) {
	cur := base
	for _, sub := range subdirs {
		cur = filepath.Join(cur, sub)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

// ensureNoSymlinkChain verifies with os.Lstat that no existing directory
// segment in subdirs beneath base is a symbolic link.
func ensureNoSymlinkChain(base string, subdirs ...string) error {
	cur := base
	for _, sub := range subdirs {
		cur = filepath.Join(cur, sub)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to modify managed path: %s is a symbolic link", cur)
		}
	}
	return nil
}

// readRealManagedDirChain reads the directory joined from base and subdirs
// only if os.Lstat confirms every segment in the chain is a real directory.
func readRealManagedDirChain(base string, subdirs ...string) ([]os.DirEntry, bool, error) {
	ok, err := isRealManagedDirChain(base, subdirs...)
	if err != nil || !ok {
		return nil, false, err
	}
	dir := filepath.Join(append([]string{base}, subdirs...)...)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return entries, true, nil
}

func removeManagedGitconfigFilesChain(base string, subdirs ...string) ([]string, error) {
	entries, ok, err := readRealManagedDirChain(base, subdirs...)
	if err != nil || !ok {
		return nil, err
	}
	dir := filepath.Join(append([]string{base}, subdirs...)...)
	var removed []string
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
			continue
		}
		childPath := filepath.Join(dir, e.Name())
		if info, lstatErr := os.Lstat(childPath); lstatErr != nil {
			if os.IsNotExist(lstatErr) {
				continue
			}
			return nil, lstatErr
		} else if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			continue
		}
		if err := os.Remove(childPath); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		removed = append(removed, e.Name())
	}
	return removed, nil
}

func removeDirIfEmpty(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return nil
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SetBinding binds an existing identity to a canonical directory or repository
// common Git directory, writes credentials/<host>.gitconfig and auth.gitconfig,
// and ensures global Git config includes auth.gitconfig. On global Git config
// failure, local file mutations are rolled back.
func (s *Store) SetBinding(ctx context.Context, b Binding) error {
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return err
	}
	defer unlock()

	id, err := s.GetIdentity(b.Identity)
	if err != nil {
		return err
	}
	return s.applyBindingLocked(ctx, id, b, nil)
}

// SetBindingIfIdentityUnchanged binds b only if, under the store lock, the
// persisted identity still matches expected (Name, Host, Account). If another
// process modified or replaced the identity in the meantime, it leaves bindings
// unchanged and returns an error wrapping ErrIdentityChanged.
func (s *Store) SetBindingIfIdentityUnchanged(ctx context.Context, b Binding, expected Identity) error {
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return err
	}
	defer unlock()

	id, err := s.GetIdentity(b.Identity)
	if err != nil {
		return err
	}
	if id != expected {
		return errIdentityChanged(b.Identity, expected, id)
	}
	return s.applyBindingLocked(ctx, id, b, nil)
}

// CreateIdentityAndBind atomically creates an immutable identity and binds it
// to scope b under a single advisory lock, rolling back both the new identity
// file and binding files if updating global Git config fails.
func (s *Store) CreateIdentityAndBind(ctx context.Context, id Identity, b Binding) (Identity, error) {
	normalized, err := normalizeAndValidateIdentity(id)
	if err != nil {
		return Identity{}, err
	}
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return Identity{}, err
	}
	defer unlock()

	if err := s.ensureIdentityDoesNotExist(normalized.Name); err != nil {
		return Identity{}, err
	}
	if err := s.checkIdentityPathsNotSymlink(normalized.Name); err != nil {
		return Identity{}, err
	}

	idPath := s.IdentityPath(normalized.Name)
	idSnap, err := captureSnapshot(idPath)
	if err != nil {
		return Identity{}, err
	}
	attrPath := s.IdentityAttributionPath(normalized.Name)
	attrSnap, err := captureSnapshot(attrPath)
	if err != nil {
		return Identity{}, err
	}
	if err := writeFileAtomic(idPath, renderIdentityConfig(normalized), 0o600); err != nil {
		return Identity{}, fmt.Errorf("writing identity %q: %w", normalized.Name, err)
	}
	if err := s.syncIdentityAttributionLocked(normalized); err != nil {
		return Identity{}, errors.Join(fmt.Errorf("writing attribution config for identity %q: %w", normalized.Name, err), restoreSnapshots([]fileSnapshot{idSnap}))
	}

	b.Identity = normalized.Name
	b.Host = normalized.Host
	if err := s.applyBindingLocked(ctx, normalized, b, []fileSnapshot{idSnap, attrSnap}); err != nil {
		return Identity{}, err
	}
	return normalized, nil
}

func (s *Store) applyBindingLocked(ctx context.Context, id Identity, b Binding, priorSnaps []fileSnapshot) error {
	if b.Kind != ScopeDirectory && b.Kind != ScopeRepository && b.Kind != ScopeOwner {
		return errors.Join(fmt.Errorf("unsupported binding scope %q", b.Kind), restoreSnapshots(priorSnaps))
	}
	host := id.Host
	if b.Host != "" {
		normHost, err := NormalizeHost(b.Host)
		if err != nil {
			return errors.Join(err, restoreSnapshots(priorSnaps))
		}
		if normHost != id.Host {
			return errors.Join(fmt.Errorf("identity %q is for host %s, not %s", id.Name, id.Host, normHost), restoreSnapshots(priorSnaps))
		}
		host = normHost
	}

	var canonPath string
	if b.Kind == ScopeOwner {
		normOwner, err := NormalizeOwner(b.Path)
		if err != nil {
			return errors.Join(err, restoreSnapshots(priorSnaps))
		}
		canonPath = normOwner
	} else {
		var err error
		canonPath, err = CanonicalizeScopePath(b.Path)
		if err != nil {
			return errors.Join(err, restoreSnapshots(priorSnaps))
		}
	}

	bindings, err := s.ListBindings()
	if err != nil {
		return errors.Join(err, restoreSnapshots(priorSnaps))
	}

	if err := s.validateCrossHostAttributionLocked(bindings, id, b.Kind, host, canonPath); err != nil {
		return errors.Join(err, restoreSnapshots(priorSnaps))
	}

	next := make([]Binding, 0, len(bindings)+1)
	for _, existing := range bindings {
		if existing.Kind == b.Kind && existing.Host == host && bindingPathsEqual(existing.Kind, existing.Path, canonPath) {
			continue
		}
		next = append(next, existing)
	}
	next = append(next, Binding{
		Identity: id.Name,
		Host:     host,
		Kind:     b.Kind,
		Path:     canonPath,
	})

	return s.commitBindingsLocked(ctx, next, priorSnaps)
}

func bindingPathsEqual(kind ScopeKind, a, b string) bool {
	if kind == ScopeOwner {
		return strings.EqualFold(a, b)
	}
	return pathsEqual(isWindowsPlatform, a, b)
}

func (s *Store) validateCrossHostAttributionLocked(bindings []Binding, candidate Identity, kind ScopeKind, host, canonPath string) error {
	// Owner bindings include their host in hasconfig:remote.*.url:https://<host>/...,
	// so two different hosts binding the same owner name do not overlap.
	if kind == ScopeOwner || (candidate.GitName == "" && candidate.GitEmail == "") {
		return nil
	}
	for _, existing := range bindings {
		if existing.Kind != kind || existing.Host == host || !pathsEqual(isWindowsPlatform, existing.Path, canonPath) {
			continue
		}
		otherID, err := s.GetIdentity(existing.Identity)
		if err != nil {
			continue
		}
		if err := checkConflictingAttributionPair(kind, canonPath, candidate, otherID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) validateCrossHostAttributionForEditLocked(bindings []Binding, updated Identity) error {
	if updated.GitName == "" && updated.GitEmail == "" {
		return nil
	}
	for _, b := range bindings {
		if b.Identity != updated.Name || b.Kind == ScopeOwner {
			continue
		}
		for _, other := range bindings {
			if other.Kind != b.Kind || other.Host == b.Host || !pathsEqual(isWindowsPlatform, other.Path, b.Path) {
				continue
			}
			otherID, err := s.GetIdentity(other.Identity)
			if err != nil {
				continue
			}
			if err := checkConflictingAttributionPair(b.Kind, b.Path, updated, otherID); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkConflictingAttributionPair(kind ScopeKind, scopePath string, a, b Identity) error {
	scopeLabel := "directory"
	if kind == ScopeRepository {
		scopeLabel = "repository"
	}
	if a.GitName != "" && b.GitName != "" && a.GitName != b.GitName {
		return fmt.Errorf(
			"conflicting Git user.name on %s (%s): identity %q (%s) sets %q while identity %q (%s) sets %q; Git only supports one user.name and user.email per repository or directory",
			scopeLabel, scopePath, a.Name, a.Host, a.GitName, b.Name, b.Host, b.GitName,
		)
	}
	if a.GitEmail != "" && b.GitEmail != "" && a.GitEmail != b.GitEmail {
		return fmt.Errorf(
			"conflicting Git user.email on %s (%s): identity %q (%s) sets %q while identity %q (%s) sets %q; Git only supports one user.name and user.email per repository or directory",
			scopeLabel, scopePath, a.Name, a.Host, a.GitEmail, b.Name, b.Host, b.GitEmail,
		)
	}
	return nil
}

// NestedAttributionWarnings inspects persisted bindings read-only and returns
// warnings when overlapping ancestor/descendant (or cross-host same-scope)
// bindings cause Git's `[includeIf]` to inherit `user.name` or `user.email`
// into a scope whose identity does not set that field.
func (s *Store) NestedAttributionWarnings(target Identity, targetBindings []Binding) []string {
	if len(targetBindings) == 0 {
		return nil
	}
	snap, err := s.LoadSnapshotReadOnly()
	if err != nil || len(snap.Bindings) == 0 {
		return nil
	}

	seen := map[string]struct{}{}
	var warnings []string
	addWarn := func(msg string) {
		if _, exists := seen[msg]; exists {
			return
		}
		seen[msg] = struct{}{}
		warnings = append(warnings, msg)
	}

	scopeLabel := func(k ScopeKind) string {
		switch k {
		case ScopeRepository:
			return "repository"
		case ScopeOwner:
			return "owner"
		default:
			return "directory"
		}
	}

	ordered := sortBindings(isWindowsPlatform, snap.Bindings)

	// Cache repo HTTPS remote owners by (repoCommonDir, host) only when both an
	// owner binding and a repository binding are involved.
	hasAnyOwnerBinding := false
	for _, b := range ordered {
		if b.Kind == ScopeOwner {
			hasAnyOwnerBinding = true
			break
		}
	}
	type repoHostKey struct {
		repo string
		host string
	}
	repoOwnersCache := map[repoHostKey][]string{}
	repoOwnersFor := func(repoCommonDir, host string) []string {
		if !hasAnyOwnerBinding {
			return nil
		}
		key := repoHostKey{repo: repoCommonDir, host: host}
		if cached, ok := repoOwnersCache[key]; ok {
			return cached
		}
		owners, err := RepoHTTPSRemoteOwners(context.Background(), s.gitClient, repoCommonDir, host)
		if err != nil {
			owners = nil
		}
		repoOwnersCache[key] = owners
		return owners
	}

	// Resolve the exact winning managed identity for user.name and user.email
	// at (kind, scopePath) using Git's renderer precedence order (owner ->
	// shallowest directory -> deepest directory -> repository).
	winningManagedAttribution := func(scopePath string, kind ScopeKind) (nameOwner *Binding, nameID Identity, emailOwner *Binding, emailID Identity) {
		for i := range ordered {
			b := ordered[i]
			covers := false
			switch b.Kind {
			case ScopeOwner:
				if kind == ScopeRepository {
					covers = slices.ContainsFunc(repoOwnersFor(scopePath, b.Host), func(o string) bool {
						return strings.EqualFold(o, b.Path)
					})
				}
			case ScopeDirectory:
				covers = kind != ScopeOwner && pathIsWithin(isWindowsPlatform, scopePath, b.Path)
			case ScopeRepository:
				covers = kind == ScopeRepository && pathsEqual(isWindowsPlatform, scopePath, b.Path)
			}
			if !covers {
				continue
			}
			id, ok := snap.Identities[b.Identity]
			if !ok {
				continue
			}
			if id.GitName != "" {
				bCopy := b
				nameOwner = &bCopy
				nameID = id
			}
			if id.GitEmail != "" {
				bCopy := b
				emailOwner = &bCopy
				emailID = id
			}
		}
		return nameOwner, nameID, emailOwner, emailID
	}

	isTargetBinding := func(owner *Binding, tb Binding, tbPath string) bool {
		return owner != nil &&
			owner.Identity == target.Name &&
			owner.Kind == tb.Kind &&
			owner.Host == tb.Host &&
			bindingPathsEqual(tb.Kind, owner.Path, tbPath)
	}

	for _, tb := range targetBindings {
		tbPath := tb.Path
		if tb.Kind == ScopeOwner {
			if norm, nErr := NormalizeOwner(tbPath); nErr == nil {
				tbPath = norm
			}
		} else if canon, cErr := CanonicalizeFSPath(tbPath); cErr == nil {
			tbPath = canon
		}

		// 1. Check whether tb itself inherits user.name or user.email from
		// another managed binding (cross-host same scope, ancestor directory,
		// or matching owner binding for a repository).
		if tb.Kind != ScopeOwner {
			tbNameOwner, tbNameID, tbEmailOwner, tbEmailID := winningManagedAttribution(tbPath, tb.Kind)
			if target.GitName == "" && tbNameOwner != nil && tbNameOwner.Identity != target.Name {
				switch {
				case tbNameOwner.Kind == ScopeOwner:
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.name %q from owner binding %s on %s (identity %q); set `--git-name` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbNameID.GitName, tbNameOwner.Path, tbNameOwner.Host, tbNameID.Name, target.Name,
					))
				case tbNameOwner.Kind == tb.Kind && pathsEqual(isWindowsPlatform, tbNameOwner.Path, tbPath):
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.name %q from %s binding to identity %q; set `--git-name` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbNameID.GitName, tbNameOwner.Host, tbNameID.Name, target.Name,
					))
				default:
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.name %q from ancestor directory binding %s (identity %q); set `--git-name` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbNameID.GitName, tbNameOwner.Path, tbNameID.Name, target.Name,
					))
				}
			}
			if target.GitEmail == "" && tbEmailOwner != nil && tbEmailOwner.Identity != target.Name {
				switch {
				case tbEmailOwner.Kind == ScopeOwner:
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.email %q from owner binding %s on %s (identity %q); set `--git-email` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbEmailID.GitEmail, tbEmailOwner.Path, tbEmailOwner.Host, tbEmailID.Name, target.Name,
					))
				case tbEmailOwner.Kind == tb.Kind && pathsEqual(isWindowsPlatform, tbEmailOwner.Path, tbPath):
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.email %q from %s binding to identity %q; set `--git-email` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbEmailID.GitEmail, tbEmailOwner.Host, tbEmailID.Name, target.Name,
					))
				default:
					addWarn(fmt.Sprintf(
						"Nested Git attribution: this %s (%s) will inherit user.email %q from ancestor directory binding %s (identity %q); set `--git-email` on %q to override it.",
						scopeLabel(tb.Kind), tbPath, tbEmailID.GitEmail, tbEmailOwner.Path, tbEmailID.Name, target.Name,
					))
				}
			}
		}

		if target.GitName == "" && target.GitEmail == "" {
			continue
		}

		// 2. Check cross-host same-scope, strict descendant, and overlapping
		// repository bindings where target's GitName or GitEmail actually wins
		// in Git precedence order.
		for i := range ordered {
			other := ordered[i]
			if other.Identity == target.Name && other.Kind == tb.Kind && other.Host == tb.Host && bindingPathsEqual(tb.Kind, other.Path, tbPath) {
				continue
			}
			otherID, ok := snap.Identities[other.Identity]
			if !ok {
				continue
			}

			sameScopeOtherHost := tb.Kind != ScopeOwner && other.Kind == tb.Kind && other.Host != tb.Host && pathsEqual(isWindowsPlatform, other.Path, tbPath)
			strictDescendant := tb.Kind == ScopeDirectory && other.Kind != ScopeOwner && pathIsWithin(isWindowsPlatform, other.Path, tbPath) && !pathsEqual(isWindowsPlatform, other.Path, tbPath)
			ownerCoversRepo := tb.Kind == ScopeOwner && other.Kind == ScopeRepository && slices.ContainsFunc(repoOwnersFor(other.Path, tb.Host), func(o string) bool {
				return strings.EqualFold(o, tbPath)
			})
			if !sameScopeOtherHost && !strictDescendant && !ownerCoversRepo {
				continue
			}

			winNameOwner, _, winEmailOwner, _ := winningManagedAttribution(other.Path, other.Kind)
			if target.GitName != "" && otherID.GitName == "" && isTargetBinding(winNameOwner, tb, tbPath) {
				if sameScopeOtherHost {
					addWarn(fmt.Sprintf(
						"Nested Git attribution: %s binding on %s (%s, identity %q) does not set user.name and will inherit %q from %q.",
						other.Host, scopeLabel(other.Kind), other.Path, otherID.Name, target.GitName, target.Name,
					))
				} else {
					addWarn(fmt.Sprintf(
						"Nested Git attribution: descendant %s (%s, identity %q) does not set user.name and will inherit %q from %q; set `--git-name` on %q to override it.",
						scopeLabel(other.Kind), other.Path, otherID.Name, target.GitName, target.Name, otherID.Name,
					))
				}
			}
			if target.GitEmail != "" && otherID.GitEmail == "" && isTargetBinding(winEmailOwner, tb, tbPath) {
				if sameScopeOtherHost {
					addWarn(fmt.Sprintf(
						"Nested Git attribution: %s binding on %s (%s, identity %q) does not set user.email and will inherit %q from %q.",
						other.Host, scopeLabel(other.Kind), other.Path, otherID.Name, target.GitEmail, target.Name,
					))
				} else {
					addWarn(fmt.Sprintf(
						"Nested Git attribution: descendant %s (%s, identity %q) does not set user.email and will inherit %q from %q; set `--git-email` on %q to override it.",
						scopeLabel(other.Kind), other.Path, otherID.Name, target.GitEmail, target.Name, otherID.Name,
					))
				}
			}
		}
	}

	sort.Strings(warnings)
	return warnings
}

// UnsetBinding removes bindings matching (kind, scopePath) and optional host.
// If host is empty, bindings for all hosts at that scope are removed. Works
// even when scopePath no longer exists on disk.
func (s *Store) UnsetBinding(ctx context.Context, kind ScopeKind, scopePath, host string) ([]Binding, error) {
	if kind != ScopeDirectory && kind != ScopeRepository && kind != ScopeOwner {
		return nil, fmt.Errorf("unsupported binding scope %q", kind)
	}
	var normHost string
	if host != "" {
		var err error
		normHost, err = NormalizeHost(host)
		if err != nil {
			return nil, err
		}
	}
	var canonPath string
	if kind == ScopeOwner {
		var err error
		canonPath, err = NormalizeOwner(scopePath)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		canonPath, err = CanonicalizeFSPath(scopePath)
		if err != nil {
			return nil, err
		}
	}

	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return nil, err
	}
	defer unlock()

	bindings, err := s.ListBindings()
	if err != nil {
		return nil, err
	}
	var kept, removed []Binding
	for _, b := range bindings {
		matchHost := normHost == "" || b.Host == normHost
		if b.Kind == kind && matchHost && bindingPathsEqual(b.Kind, b.Path, canonPath) {
			removed = append(removed, b)
			continue
		}
		kept = append(kept, b)
	}
	if len(removed) == 0 {
		return nil, ErrBindingNotFound
	}
	if err := s.commitBindingsLocked(ctx, kept, nil); err != nil {
		return nil, err
	}
	return removed, nil
}

// DeleteIdentity removes the named identity, any bindings referencing it,
// unused per-host credential files, and the global Git include when no bindings
// remain, returning the identity and bindings actually deleted under the store
// lock. Never logs out saved accounts. If unlinking the identity file fails
// after updating bindings, all updated files (including the global Git config)
// are rolled back.
func (s *Store) DeleteIdentity(ctx context.Context, name string) (Identity, []Binding, error) {
	return s.deleteIdentity(ctx, name, false, Identity{}, nil)
}

// DeleteIdentityIfUnchanged deletes name only if, under the store lock, the
// persisted identity (name, host, account) and its current bindings still match
// expected and expectedBindings. If another process modified or replaced the
// identity or its bindings in the meantime, it leaves the store unchanged and
// returns an error wrapping ErrIdentityChanged.
func (s *Store) DeleteIdentityIfUnchanged(ctx context.Context, name string, expected Identity, expectedBindings []Binding) (Identity, []Binding, error) {
	return s.deleteIdentity(ctx, name, true, expected, expectedBindings)
}

func errIdentityChanged(name string, expected, current Identity) error {
	formatSummary := func(id Identity) string {
		var details []string
		details = append(details, id.Account)
		if expected.SSHHost != current.SSHHost {
			details = append(details, fmt.Sprintf("ssh=%q", id.SSHHost))
		}
		if expected.GitName != current.GitName {
			details = append(details, fmt.Sprintf("gitName=%q", id.GitName))
		}
		if expected.GitEmail != current.GitEmail {
			details = append(details, fmt.Sprintf("gitEmail=%q", id.GitEmail))
		}
		return fmt.Sprintf("%s (%s)", id.Host, strings.Join(details, ", "))
	}
	return fmt.Errorf("%w: identity %q changed from %s to %s; retry the command",
		ErrIdentityChanged, name, formatSummary(expected), formatSummary(current))
}

func (s *Store) deleteIdentity(ctx context.Context, name string, checkExpected bool, expected Identity, expectedBindings []Binding) (Identity, []Binding, error) {
	if err := ValidateName(name); err != nil {
		return Identity{}, nil, err
	}
	unlock, err := acquireLock(ctx, s.lockPath())
	if err != nil {
		return Identity{}, nil, err
	}
	defer unlock()

	current, err := s.GetIdentity(name)
	if err != nil {
		return Identity{}, nil, err
	}
	bindings, err := s.ListBindings()
	if err != nil {
		return Identity{}, nil, err
	}

	var kept, removed []Binding
	for _, b := range bindings {
		if b.Identity == name {
			removed = append(removed, b)
			continue
		}
		kept = append(kept, b)
	}

	if checkExpected {
		if current != expected {
			return Identity{}, nil, errIdentityChanged(name, expected, current)
		}
		if !bindingsMatch(removed, expectedBindings) {
			return Identity{}, nil, fmt.Errorf("%w: bindings for identity %q changed while awaiting confirmation; retry the command",
				ErrIdentityChanged, name)
		}
	}

	idPath := s.IdentityPath(name)
	idSnap, err := captureSnapshot(idPath)
	if err != nil {
		return Identity{}, nil, err
	}
	var rollbackSnaps []fileSnapshot
	var restoreGlobal func() error

	if len(removed) > 0 {
		snaps, globalRestore, err := s.commitBindingsWithRollbackLocked(ctx, kept, nil)
		if err != nil {
			return Identity{}, nil, err
		}
		rollbackSnaps = snaps
		restoreGlobal = globalRestore
	}

	rollbackDelete := func() error {
		var rbErr error
		if restoreGlobal != nil {
			rbErr = errors.Join(rbErr, restoreGlobal())
		}
		rbErr = errors.Join(rbErr, restoreSnapshots(rollbackSnaps))
		return rbErr
	}

	if err := os.Remove(idPath); err != nil && !os.IsNotExist(err) {
		return Identity{}, nil, errors.Join(fmt.Errorf("removing identity %q: %w", name, err), rollbackDelete())
	}

	if ok, dirErr := isRealManagedDirChain(s.configDir, identitiesSubdir, attributionSubdir); dirErr != nil {
		return Identity{}, nil, errors.Join(
			fmt.Errorf("inspecting attribution directory for identity %q: %w", name, dirErr),
			restoreSnapshots([]fileSnapshot{idSnap}),
			rollbackDelete(),
		)
	} else if ok {
		attrPath := s.IdentityAttributionPath(name)
		info, lstatErr := os.Lstat(attrPath)
		if lstatErr != nil && !os.IsNotExist(lstatErr) {
			return Identity{}, nil, errors.Join(
				fmt.Errorf("inspecting attribution config for identity %q: %w", name, lstatErr),
				restoreSnapshots([]fileSnapshot{idSnap}),
				rollbackDelete(),
			)
		}
		if lstatErr == nil && info.Mode()&os.ModeSymlink == 0 {
			if err := os.Remove(attrPath); err != nil && !os.IsNotExist(err) {
				return Identity{}, nil, errors.Join(
					fmt.Errorf("removing attribution config for identity %q: %w", name, err),
					restoreSnapshots([]fileSnapshot{idSnap}),
					rollbackDelete(),
				)
			}
			_ = removeDirIfEmpty(filepath.Join(s.configDir, identitiesSubdir, attributionSubdir))
		}
	}
	return current, removed, nil
}

func bindingsMatch(a, b []Binding) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Identity != b[i].Identity ||
			a[i].Host != b[i].Host ||
			a[i].Kind != b[i].Kind ||
			!bindingPathsEqual(a[i].Kind, a[i].Path, b[i].Path) {
			return false
		}
	}
	return true
}

// commitBindingsLocked writes per-host credential configs and auth.gitconfig,
// updates the global Git include, and prunes orphaned credential files only
// after auth.gitconfig and global config are published.
func (s *Store) commitBindingsLocked(ctx context.Context, next []Binding, priorSnaps []fileSnapshot) error {
	_, _, err := s.commitBindingsWithRollbackLocked(ctx, next, priorSnaps)
	return err
}

func (s *Store) commitBindingsWithRollbackLocked(ctx context.Context, next []Binding, priorSnaps []fileSnapshot) ([]fileSnapshot, func() error, error) {
	snaps := append([]fileSnapshot(nil), priorSnaps...)
	authSnap, err := captureSnapshot(s.AuthConfigPath())
	if err != nil {
		return nil, nil, errors.Join(err, restoreSnapshots(snaps))
	}
	snaps = append(snaps, authSnap)

	activeHosts := map[string]bool{}
	activeOwnerHosts := map[string]bool{}
	activeOwnerIdentities := map[string]bool{}
	boundIdentities := map[string]Identity{}
	needSSHConfig := false
	for _, b := range next {
		if b.Kind == ScopeOwner {
			activeOwnerHosts[b.Host] = true
			activeOwnerIdentities[b.Identity] = true
		} else {
			activeHosts[b.Host] = true
		}
		if _, loaded := boundIdentities[b.Identity]; !loaded {
			id, getErr := s.GetIdentity(b.Identity)
			if getErr != nil {
				return nil, nil, errors.Join(
					fmt.Errorf("loading retained bound identity %q: %w", b.Identity, getErr),
					restoreSnapshots(snaps),
				)
			}
			boundIdentities[b.Identity] = id
			if id.SSHHost != "" {
				needSSHConfig = true
			}
		}
	}

	credDir := filepath.Join(s.configDir, credentialsSubdir)
	ownerCredDir := filepath.Join(credDir, ownersSubdir)
	sshCredDir := filepath.Join(credDir, sshSubdir)
	var existingCredFiles []string
	if entries, ok, err := readRealManagedDirChain(s.configDir, credentialsSubdir); err == nil && ok {
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
				continue
			}
			p := filepath.Join(credDir, e.Name())
			existingCredFiles = append(existingCredFiles, e.Name())
			snap, snapErr := captureSnapshot(p)
			if snapErr != nil {
				return nil, nil, errors.Join(snapErr, restoreSnapshots(snaps))
			}
			snaps = append(snaps, snap)
		}
	}
	var existingOwnerCredFiles []string
	if entries, ok, err := readRealManagedDirChain(s.configDir, credentialsSubdir, ownersSubdir); err == nil && ok {
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
				continue
			}
			p := filepath.Join(ownerCredDir, e.Name())
			existingOwnerCredFiles = append(existingOwnerCredFiles, e.Name())
			snap, snapErr := captureSnapshot(p)
			if snapErr != nil {
				return nil, nil, errors.Join(snapErr, restoreSnapshots(snaps))
			}
			snaps = append(snaps, snap)
		}
	}
	var existingSSHConfig bool
	if ok, err := isRealManagedDirChain(s.configDir, credentialsSubdir, sshSubdir); err == nil && ok {
		sshPath := s.SSHConfigPath()
		if info, lstatErr := os.Lstat(sshPath); lstatErr == nil && info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
			existingSSHConfig = true
			snap, snapErr := captureSnapshot(sshPath)
			if snapErr != nil {
				return nil, nil, errors.Join(snapErr, restoreSnapshots(snaps))
			}
			snaps = append(snaps, snap)
		}
	}

	// 1. Write required per-host credential files, credentials/ssh/config.gitconfig
	// (only when at least one bound identity sets SSHHost), and attribution-only
	// files for attributed owner-bound identities BEFORE publishing auth.gitconfig.
	if len(activeHosts) > 0 {
		if err := ensureNoSymlinkChain(s.configDir, credentialsSubdir); err != nil {
			return nil, nil, errors.Join(err, restoreSnapshots(snaps))
		}
	}
	for host := range activeHosts {
		credPath := s.CredentialPath(host)
		if info, err := os.Lstat(credPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.Join(fmt.Errorf("refusing to write credential config: %s is a symbolic link", credPath), restoreSnapshots(snaps))
		}
		if _, err := os.Stat(credPath); os.IsNotExist(err) {
			snaps = append(snaps, fileSnapshot{path: credPath, existed: false})
		}
		data := renderCredentialConfig(isWindowsPlatform, host, s.ghPath)
		if err := writeFileAtomic(credPath, data, 0o600); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing credential config for %s: %w", host, err), restoreSnapshots(snaps))
		}
	}
	if needSSHConfig {
		if err := ensureNoSymlinkChain(s.configDir, credentialsSubdir, sshSubdir); err != nil {
			return nil, nil, errors.Join(err, restoreSnapshots(snaps))
		}
		sshPath := s.SSHConfigPath()
		if info, err := os.Lstat(sshPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.Join(fmt.Errorf("refusing to write SSH config: %s is a symbolic link", sshPath), restoreSnapshots(snaps))
		}
		if !existingSSHConfig {
			snaps = append(snaps, fileSnapshot{path: sshPath, existed: false})
		}
		data := renderSSHConfig(isWindowsPlatform, s.ghPath)
		if err := writeFileAtomic(sshPath, data, 0o600); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing scoped SSH config: %w", err), restoreSnapshots(snaps))
		}
	}
	if len(activeOwnerHosts) > 0 {
		if err := ensureNoSymlinkChain(s.configDir, credentialsSubdir, ownersSubdir); err != nil {
			return nil, nil, errors.Join(err, restoreSnapshots(snaps))
		}
	}
	for host := range activeOwnerHosts {
		ownerCredPath := s.CredentialOwnerPath(host)
		if info, err := os.Lstat(ownerCredPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.Join(fmt.Errorf("refusing to write owner credential config: %s is a symbolic link", ownerCredPath), restoreSnapshots(snaps))
		}
		if _, err := os.Stat(ownerCredPath); os.IsNotExist(err) {
			snaps = append(snaps, fileSnapshot{path: ownerCredPath, existed: false})
		}
		data := renderOwnerCredentialConfig(isWindowsPlatform, host, s.ghPath)
		if err := writeFileAtomic(ownerCredPath, data, 0o600); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing owner credential config for %s: %w", host, err), restoreSnapshots(snaps))
		}
	}
	for idName := range activeOwnerIdentities {
		id, ok := boundIdentities[idName]
		if !ok || (id.GitName == "" && id.GitEmail == "") {
			continue
		}
		if err := s.checkIdentityPathsNotSymlink(idName); err != nil {
			return nil, nil, errors.Join(err, restoreSnapshots(snaps))
		}
		attrPath := s.IdentityAttributionPath(idName)
		if _, err := os.Stat(attrPath); os.IsNotExist(err) {
			snaps = append(snaps, fileSnapshot{path: attrPath, existed: false})
		}
		if err := s.syncIdentityAttributionLocked(id); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing attribution config for %q: %w", idName, err), restoreSnapshots(snaps))
		}
	}

	// 2. Publish auth.gitconfig (or remove when 0 bindings remain).
	if len(next) == 0 {
		if err := os.Remove(s.AuthConfigPath()); err != nil && !os.IsNotExist(err) {
			return nil, nil, errors.Join(fmt.Errorf("removing auth.gitconfig: %w", err), restoreSnapshots(snaps))
		}
	} else {
		sshCanon := ""
		if needSSHConfig {
			sshCanon = s.canonicalManagedPath(s.SSHConfigPath())
		}
		authData := renderAuthConfig(
			isWindowsPlatform,
			next,
			func(host string) string { return s.canonicalManagedPath(s.CredentialPath(host)) },
			func(host string) string { return s.canonicalManagedPath(s.CredentialOwnerPath(host)) },
			func(name string) string { return s.canonicalManagedPath(s.IdentityPath(name)) },
			func(name string) string { return s.canonicalManagedPath(s.IdentityAttributionPath(name)) },
			sshCanon,
			func(name string) (Identity, bool) {
				id, ok := boundIdentities[name]
				return id, ok
			},
		)
		if err := writeFileAtomic(s.AuthConfigPath(), authData, 0o600); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing auth.gitconfig: %w", err), restoreSnapshots(snaps))
		}
	}

	// 3. Update global Git config include (capturing a rollback hook if mutated).
	authCanon, err := CanonicalizeFSPath(s.AuthConfigPath())
	if err != nil {
		return nil, nil, errors.Join(err, restoreSnapshots(snaps))
	}
	restoreGlobal, _, err := s.updateGlobalInclude(ctx, authCanon, len(next) > 0)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("updating global Git configuration: %w", err), restoreSnapshots(snaps))
	}

	// 4. Prune orphaned credential and SSH config files ONLY AFTER auth.gitconfig and global config are live.
	if ok, _ := isRealManagedDirChain(s.configDir, credentialsSubdir); ok {
		for _, fileName := range existingCredFiles {
			host := strings.TrimSuffix(fileName, gitconfigSuffix)
			if activeHosts[host] {
				continue
			}
			target := filepath.Join(credDir, fileName)
			if info, lstatErr := os.Lstat(target); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				var rbErr error
				if restoreGlobal != nil {
					rbErr = errors.Join(rbErr, restoreGlobal())
				}
				rbErr = errors.Join(rbErr, restoreSnapshots(snaps))
				return nil, nil, errors.Join(fmt.Errorf("removing unused credential config %q: %w", fileName, err), rbErr)
			}
		}
	}
	if !needSSHConfig && existingSSHConfig {
		if ok, _ := isRealManagedDirChain(s.configDir, credentialsSubdir, sshSubdir); ok {
			sshPath := s.SSHConfigPath()
			if info, lstatErr := os.Lstat(sshPath); lstatErr == nil && info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
				if err := os.Remove(sshPath); err != nil && !os.IsNotExist(err) {
					var rbErr error
					if restoreGlobal != nil {
						rbErr = errors.Join(rbErr, restoreGlobal())
					}
					rbErr = errors.Join(rbErr, restoreSnapshots(snaps))
					return nil, nil, errors.Join(fmt.Errorf("removing unused scoped SSH config: %w", err), rbErr)
				}
			}
			_ = removeDirIfEmpty(sshCredDir)
		}
	}
	if ok, _ := isRealManagedDirChain(s.configDir, credentialsSubdir, ownersSubdir); ok {
		for _, fileName := range existingOwnerCredFiles {
			host := strings.TrimSuffix(fileName, gitconfigSuffix)
			if !activeOwnerHosts[host] {
				target := filepath.Join(ownerCredDir, fileName)
				if info, lstatErr := os.Lstat(target); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
					var rbErr error
					if restoreGlobal != nil {
						rbErr = errors.Join(rbErr, restoreGlobal())
					}
					rbErr = errors.Join(rbErr, restoreSnapshots(snaps))
					return nil, nil, errors.Join(fmt.Errorf("removing unused owner credential config %q: %w", fileName, err), rbErr)
				}
			}
		}
		if len(activeOwnerHosts) == 0 {
			_ = removeDirIfEmpty(ownerCredDir)
		}
	}

	return snaps, restoreGlobal, nil
}

// updateGlobalInclude ensures the target global Git config includes authPath at
// the end (after any existing [credential*], [include], or [includeIf] entries)
// when present is true, or removes it from all global config files when present
// is false. When the desired state is already satisfied, no file is modified so
// concurrent Git commands observe zero gap. Rewrites run via Git on a temp copy
// (handling single-line [include] sections safely) and atomically rename over
// the symlink-resolved target file so dotfiles symlinks remain intact.
func (s *Store) updateGlobalInclude(ctx context.Context, authPath string, present bool) (func() error, bool, error) {
	if s.globalIncludeUpdater != nil {
		if err := s.globalIncludeUpdater(ctx, authPath, present); err != nil {
			return nil, false, err
		}
		return func() error {
			return s.globalIncludeUpdater(ctx, authPath, !present)
		}, true, nil
	}

	state, err := s.inspectGlobalIncludeState(ctx, authPath)
	if err != nil {
		return nil, false, err
	}
	if !present && state.matchCount == 0 {
		return nil, false, nil
	}

	targetPath, err := s.resolveWritableGlobalConfigPath()
	if err != nil {
		return nil, false, err
	}
	canonTarget, err := CanonicalizeFSPath(targetPath)
	if err != nil {
		return nil, false, err
	}

	includeAlreadyLast := state.matchCount == 1 &&
		state.exactSingleMatch &&
		pathsEqual(isWindowsPlatform, state.singleMatchOrigin, canonTarget) &&
		state.lastMatchIdx > state.lastTrailingOverrideIdx
	if present && includeAlreadyLast {
		return nil, false, nil
	}

	type globalUndoOp struct {
		filePath      string
		removeValues  []string
		appendInclude bool
	}
	var undoOps []globalUndoOp
	runUndo := func() error {
		var errs []error
		for _, op := range slices.Backward(undoOps) {

			if err := s.rewriteGlobalConfigFileLocked(ctx, op.filePath, op.removeValues, authPath, op.appendInclude); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	// 1. Remove stale authPath includes from any OTHER global config file
	// (for example $XDG_CONFIG_HOME/git/config when writing to ~/.gitconfig).
	for _, origin := range slices.Sorted(maps.Keys(state.matchedByOrigin)) {
		if pathsEqual(isWindowsPlatform, origin, canonTarget) {
			continue
		}
		originPath := filepath.FromSlash(origin)
		if err := s.rewriteGlobalConfigFileLocked(ctx, originPath, state.matchedByOrigin[origin], authPath, false); err != nil {
			return nil, false, errors.Join(err, runUndo())
		}
		undoOps = append(undoOps, globalUndoOp{
			filePath:      originPath,
			appendInclude: true,
		})
	}

	// 2. Update the target global config file when present is true or it had matches.
	targetMatches := state.matchesForOrigin(canonTarget)
	if present || len(targetMatches) > 0 {
		if err := s.rewriteGlobalConfigFileLocked(ctx, targetPath, targetMatches, authPath, present); err != nil {
			return nil, false, errors.Join(err, runUndo())
		}
		if present {
			undoOps = append(undoOps, globalUndoOp{
				filePath:      targetPath,
				removeValues:  []string{authPath},
				appendInclude: len(targetMatches) > 0,
			})
		} else {
			undoOps = append(undoOps, globalUndoOp{
				filePath:      targetPath,
				appendInclude: true,
			})
		}
	}

	return runUndo, len(undoOps) > 0, nil
}

// rewriteGlobalConfigFileLocked updates a Git config file using Git's standard
// `<target>.lock` exclusive lockfile protocol (`O_CREATE|O_EXCL`). It holds
// `<target>.lock` from before reading the target file through writing and
// atomically renaming `<target>.lock` over `<target>`, preserving symlinks and
// preventing lost updates from concurrent `git config` processes.
func (s *Store) rewriteGlobalConfigFileLocked(ctx context.Context, filePath string, removeRawValues []string, authPath string, appendInclude bool) error {
	// Follow symlinks so dotfiles symlinks (~/.gitconfig -> ~/dotfiles/.gitconfig) stay intact.
	writeTarget := filePath
	if resolved, err := filepath.EvalSymlinks(filePath); err == nil {
		writeTarget = resolved
	}

	parentDir := filepath.Dir(writeTarget)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return err
	}
	if resolvedDir, err := filepath.EvalSymlinks(parentDir); err == nil {
		writeTarget = filepath.Join(resolvedDir, filepath.Base(writeTarget))
		parentDir = resolvedDir
	}

	perm := os.FileMode(0o644)
	if info, err := os.Stat(writeTarget); err == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}

	lockPath := writeTarget + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, perm)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("unable to lock %s: %s already exists", writeTarget, lockPath)
		}
		return err
	}
	lockOpen := true
	cleanupLock := true
	defer func() {
		if lockOpen {
			_ = lockFile.Close()
		}
		if cleanupLock {
			_ = os.Remove(lockPath)
		}
	}()

	// Read current target bytes AFTER acquiring `<writeTarget>.lock` so no
	// concurrent edit between inspect and lock can be lost.
	data, err := os.ReadFile(writeTarget)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	if len(removeRawValues) > 0 && len(data) > 0 {
		scratch, err := os.CreateTemp(parentDir, ".gh-edit-*")
		if err != nil {
			return err
		}
		scratchPath := scratch.Name()
		defer func() {
			_ = os.Remove(scratchPath)
		}()
		if _, err := scratch.Write(data); err != nil {
			_ = scratch.Close()
			return err
		}
		if err := scratch.Close(); err != nil {
			return err
		}

		// Use Git's own config editor on the private scratch copy so single-line
		// `[include] path = ...`, multiline continuations, and inline comments
		// are edited accurately while we continue holding `<writeTarget>.lock`.
		// Isolate from ambient global/system config so a corrupted auth.gitconfig
		// cannot prevent unsetting its include entry.
		emptyDir, err := os.MkdirTemp("", "gh-git-isolated-*")
		if err != nil {
			return err
		}
		defer func() {
			_ = os.RemoveAll(emptyDir)
		}()

		seenRaw := map[string]bool{}
		for _, rawVal := range removeRawValues {
			if seenRaw[rawVal] {
				continue
			}
			seenRaw[rawVal] = true
			pattern := "^" + regexp.QuoteMeta(rawVal) + "$"
			unsetCmd, err := s.gitClient.Command(ctx, "config", "--file", scratchPath, "--unset-all", "include.path", pattern)
			if err != nil {
				return err
			}
			isolateGitFileConfigCmd(unsetCmd, emptyDir)
			if _, err := unsetCmd.Output(); err != nil {
				var gitErr *git.GitError
				if !errors.As(err, &gitErr) || gitErr.ExitCode != 5 {
					return err
				}
			}
		}
		data, err = os.ReadFile(scratchPath)
		if err != nil {
			return err
		}
	}

	data = pruneEmptyTrailingIncludeHeader(data)
	if appendInclude {
		lineEnding := "\n"
		if bytes.Contains(data, []byte("\r\n")) {
			lineEnding = "\r\n"
		}
		trimmed := bytes.TrimRight(data, "\r\n")
		var buf bytes.Buffer
		if len(trimmed) > 0 {
			buf.Write(trimmed)
			buf.WriteString(lineEnding)
			buf.WriteString(lineEnding)
		}
		buf.WriteString("[include]")
		buf.WriteString(lineEnding)
		buf.WriteString("\tpath = ")
		buf.WriteString(escapeGitConfigValue(authPath))
		buf.WriteString(lineEnding)
		data = buf.Bytes()
	}

	if _, err := lockFile.Write(data); err != nil {
		return err
	}
	if err := lockFile.Sync(); err != nil {
		return err
	}
	lockOpen = false
	if err := lockFile.Close(); err != nil {
		return err
	}
	if err := renameAtomic(lockPath, writeTarget); err != nil {
		return err
	}
	cleanupLock = false
	return nil
}

// pruneEmptyTrailingIncludeHeader removes an empty `[include]` header left
// behind at EOF after `git config --unset-all` unsets its only `path` line.
func pruneEmptyTrailingIncludeHeader(data []byte) []byte {
	trimmed := bytes.TrimRight(data, " \t\r\n")
	if len(trimmed) == 0 {
		return nil
	}
	lineEnding := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		lineEnding = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(string(trimmed), "\r\n", "\n"), "\n")
	if len(lines) > 0 && strings.EqualFold(strings.TrimSpace(lines[len(lines)-1]), "[include]") {
		lines = lines[:len(lines)-1]
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			return nil
		}
		return []byte(strings.Join(lines, lineEnding) + lineEnding)
	}
	return data
}

type globalIncludeState struct {
	matchedByOrigin         map[string][]string
	singleMatchOrigin       string
	matchCount              int
	exactSingleMatch        bool
	lastMatchIdx            int
	lastTrailingOverrideIdx int
}

func (g globalIncludeState) matchesForOrigin(canonOrigin string) []string {
	for origin, vals := range g.matchedByOrigin {
		if pathsEqual(isWindowsPlatform, origin, canonOrigin) {
			return vals
		}
	}
	return nil
}

func (s *Store) inspectGlobalIncludeState(ctx context.Context, authPath string) (globalIncludeState, error) {
	state := globalIncludeState{
		matchedByOrigin:         map[string][]string{},
		lastMatchIdx:            -1,
		lastTrailingOverrideIdx: -1,
	}

	candidates, err := s.globalConfigCandidatePaths()
	if err != nil {
		return state, err
	}

	var existingFiles []string
	seenCanon := map[string]bool{}
	for _, candidate := range candidates {
		info, statErr := os.Stat(candidate)
		if os.IsNotExist(statErr) || (statErr == nil && info.IsDir()) {
			continue
		}
		if statErr != nil {
			return state, statErr
		}
		absPath := candidate
		if abs, absErr := filepath.Abs(candidate); absErr == nil {
			absPath = abs
		}
		canonKey := absPath
		if c, cErr := CanonicalizeFSPath(absPath); cErr == nil {
			canonKey = c
		}
		if isWindowsPlatform {
			canonKey = strings.ToLower(canonKey)
		}
		if seenCanon[canonKey] {
			continue
		}
		seenCanon[canonKey] = true
		existingFiles = append(existingFiles, absPath)
	}
	if len(existingFiles) == 0 {
		return state, nil
	}

	// Inspect each global config file directly with --no-includes and isolated
	// ambient Git env so a corrupted auth.gitconfig or included identity file
	// cannot cause Git to abort before reporting or removing the include entry.
	emptyDir, err := os.MkdirTemp("", "gh-git-isolated-*")
	if err != nil {
		return state, err
	}
	defer func() {
		_ = os.RemoveAll(emptyDir)
	}()

	entryIdx := 0
	for _, filePath := range existingFiles {
		cmd, err := s.gitClient.Command(ctx, "config", "--no-includes", "--file", filePath, "--show-origin", "--null", "--list")
		if err != nil {
			return state, err
		}
		isolateGitFileConfigCmd(cmd, emptyDir)
		out, err := cmd.Output()
		if err != nil {
			if gitErr, ok := errors.AsType[*git.GitError](err); ok {
				if gitErr.ExitCode == 1 {
					continue
				}
				if gitErr.ExitCode == 128 {
					if _, statErr := os.Stat(filePath); errors.Is(statErr, os.ErrNotExist) {
						continue
					}
				}
			}
			return state, err
		}

		// Output format without --show-scope: <origin>\0<key>[\n<value>]\0
		parts := bytes.Split(out, []byte{0})
		for i := 0; i+1 < len(parts); i += 2 {
			origin := string(parts[i])
			kv := string(parts[i+1])
			if origin == "" && kv == "" {
				continue
			}
			originFile, _ := strings.CutPrefix(origin, "file:")
			canonOrigin := originFile
			if c, cErr := CanonicalizeFSPath(originFile); cErr == nil {
				canonOrigin = c
			}
			key, val, _ := strings.Cut(kv, "\n")
			lowerKey := strings.ToLower(key)

			isAuthMatch := false
			if lowerKey == "include.path" {
				resolved := resolveIncludePath(filepath.Dir(originFile), val)
				if pathsEqual(isWindowsPlatform, resolved, authPath) {
					isAuthMatch = true
					state.matchedByOrigin[canonOrigin] = append(state.matchedByOrigin[canonOrigin], val)
					state.matchCount++
					state.lastMatchIdx = entryIdx
					state.singleMatchOrigin = canonOrigin
					state.exactSingleMatch = (state.matchCount == 1 && val == authPath)
				}
			}

			// Any non-authPath credential.*, user.name, user.email, core.sshCommand,
			// ssh.variant, include.path, or includeif.*.path entry appearing after
			// auth.gitconfig can override `gh`'s bindings, scoped SSH, or attribution.
			if !isAuthMatch && isManagedOverrideKey(lowerKey) {
				state.lastTrailingOverrideIdx = entryIdx
			}
			entryIdx++
		}
	}
	return state, nil
}

func isManagedOverrideKey(lowerKey string) bool {
	return strings.HasPrefix(lowerKey, "credential.") ||
		lowerKey == "user.name" ||
		lowerKey == "user.email" ||
		lowerKey == "core.sshcommand" ||
		lowerKey == "ssh.variant" ||
		lowerKey == "include.path" ||
		(strings.HasPrefix(lowerKey, "includeif.") && strings.HasSuffix(lowerKey, ".path"))
}

// gitUserHomeDir resolves the home directory used by Git for `--global`
// configuration and `~/` include expansion. On Windows, Git for Windows checks
// HOME, then HOMEDRIVE+HOMEPATH (when the directory exists and is not under
// %SystemRoot%\system32), then USERPROFILE.
func gitUserHomeDir() (string, error) {
	return gitUserHomeDirFor(isWindowsPlatform, os.LookupEnv, func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && info.IsDir()
	}, os.UserHomeDir)
}

func gitUserHomeDirFor(isWindows bool, lookupEnv func(string) (string, bool), isDir func(string) bool, osHome func() (string, error)) (string, error) {
	if isWindows {
		if home, ok := lookupEnv("HOME"); ok && home != "" {
			return home, nil
		}
		if drive, okD := lookupEnv("HOMEDRIVE"); okD && drive != "" {
			if homePath, okP := lookupEnv("HOMEPATH"); okP && homePath != "" {
				candidate := drive + homePath
				if !isWindowsSystem32Path(candidate, lookupEnv) && isDir(candidate) {
					return candidate, nil
				}
			}
		}
		if profile, ok := lookupEnv("USERPROFILE"); ok && profile != "" {
			return profile, nil
		}
	}
	return osHome()
}

func isWindowsSystem32Path(p string, lookupEnv func(string) (string, bool)) bool {
	norm := normalizeGitPath(true, p)
	if norm == "" {
		return false
	}
	for _, k := range []string{"SystemRoot", "WINDIR"} {
		if sr, ok := lookupEnv(k); ok && sr != "" {
			sys32 := strings.TrimRight(normalizeGitPath(true, sr), "/") + "/system32"
			if pathIsWithin(true, norm, sys32) {
				return true
			}
		}
	}
	lower := strings.ToLower(norm)
	if _, rest, ok := strings.Cut(lower, "/windows/system32"); ok {
		if rest == "" || strings.HasPrefix(rest, "/") {
			return true
		}
	}
	return false
}

// globalConfigCandidatePaths returns the global Git config files Git reads in
// ascending precedence order (XDG config before ~/.gitconfig), honoring
// StoreOptions.GlobalGitConfig and GIT_CONFIG_GLOBAL.
func (s *Store) globalConfigCandidatePaths() ([]string, error) {
	if s.globalGitConfig != "" {
		return []string{s.globalGitConfig}, nil
	}
	if envGlobal, ok := os.LookupEnv("GIT_CONFIG_GLOBAL"); ok {
		if envGlobal == "" || envGlobal == os.DevNull || (isWindowsPlatform && strings.EqualFold(envGlobal, "NUL")) {
			return nil, nil
		}
		return []string{envGlobal}, nil
	}
	home, err := gitUserHomeDir()
	if err != nil {
		return nil, err
	}
	xdgBase := os.Getenv("XDG_CONFIG_HOME")
	if xdgBase == "" {
		xdgBase = filepath.Join(home, ".config")
	}
	return []string{
		filepath.Join(xdgBase, "git", "config"),
		filepath.Join(home, ".gitconfig"),
	}, nil
}

// resolveWritableGlobalConfigPath follows Git's `--global` write precedence:
// explicit StoreOptions.GlobalGitConfig > GIT_CONFIG_GLOBAL > ~/.gitconfig
// (when ~/.gitconfig exists or $XDG_CONFIG_HOME/git/config does not) >
// $XDG_CONFIG_HOME/git/config.
func (s *Store) resolveWritableGlobalConfigPath() (string, error) {
	if s.globalGitConfig != "" {
		return s.globalGitConfig, nil
	}
	if envGlobal := os.Getenv("GIT_CONFIG_GLOBAL"); envGlobal != "" {
		return envGlobal, nil
	}
	home, err := gitUserHomeDir()
	if err != nil {
		return "", err
	}
	homeCfg := filepath.Join(home, ".gitconfig")
	if _, err := os.Stat(homeCfg); err == nil {
		return homeCfg, nil
	}
	xdgBase := os.Getenv("XDG_CONFIG_HOME")
	if xdgBase == "" {
		xdgBase = filepath.Join(home, ".config")
	}
	xdgCfg := filepath.Join(xdgBase, "git", "config")
	if _, err := os.Stat(xdgCfg); err == nil {
		return xdgCfg, nil
	}
	return homeCfg, nil
}

// resolveIncludePath resolves a Git include.path value relative to baseDir
// (the directory containing the including Git config file), expanding leading
// "~/" against the user's home directory and resolving symlinks physically
// before collapsing "..".
func resolveIncludePath(baseDir, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	sep := string(filepath.Separator)
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := gitUserHomeDir(); err == nil && home != "" {
			p = home + sep + p[2:]
		}
	} else if !filepath.IsAbs(p) && baseDir != "" {
		p = baseDir + sep + p
	}
	if canon, err := CanonicalizeFSPath(p); err == nil {
		return canon
	}
	return normalizeGitPath(isWindowsPlatform, p)
}

func (s *Store) ensureIdentityDoesNotExist(name string) error {
	existing, err := s.ListIdentities()
	if err != nil {
		return err
	}
	for _, id := range existing {
		if strings.EqualFold(id.Name, name) {
			return fmt.Errorf("%w: %s", ErrIdentityExists, id.Name)
		}
	}
	return nil
}

func normalizeAndValidateIdentity(id Identity) (Identity, error) {
	if err := ValidateName(id.Name); err != nil {
		return Identity{}, err
	}
	host, err := NormalizeHost(id.Host)
	if err != nil {
		return Identity{}, err
	}
	if err := ValidateAccount(id.Account); err != nil {
		return Identity{}, err
	}
	var gitName, gitEmail string
	if id.GitName != "" {
		gitName, err = NormalizeGitName(id.GitName)
		if err != nil {
			return Identity{}, err
		}
	}
	if id.GitEmail != "" {
		gitEmail, err = NormalizeGitEmail(id.GitEmail)
		if err != nil {
			return Identity{}, err
		}
	}
	var sshHost string
	if id.SSHHost != "" {
		if err := ValidateSSHHost(id.SSHHost); err != nil {
			return Identity{}, err
		}
		sshHost = id.SSHHost
	}
	return Identity{
		Name:     id.Name,
		Host:     host,
		Account:  id.Account,
		GitName:  gitName,
		GitEmail: gitEmail,
		SSHHost:  sshHost,
	}, nil
}
