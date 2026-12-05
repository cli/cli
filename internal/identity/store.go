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
	credentialsSubdir = "credentials"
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

// CredentialPath returns the path to <configDir>/credentials/<host>.gitconfig.
func (s *Store) CredentialPath(host string) string {
	return filepath.Join(s.configDir, credentialsSubdir, host+gitconfigSuffix)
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

// ManagedFilePaths returns canonicalized paths of all gh-managed Git config
// files currently on disk (auth.gitconfig, identities/*.gitconfig, and
// credentials/*.gitconfig), plus auth.gitconfig itself even if not yet created.
func (s *Store) ManagedFilePaths() []string {
	var paths []string
	add := func(p string) {
		if canon, err := CanonicalizeFSPath(p); err == nil {
			paths = append(paths, canon)
		}
	}
	add(s.AuthConfigPath())
	for _, sub := range []string{identitiesSubdir, credentialsSubdir} {
		dir := filepath.Join(s.configDir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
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

// CreateIdentity persists a new immutable identity under
// identities/<name>.gitconfig.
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
	if err := writeFileAtomic(s.IdentityPath(normalized.Name), renderIdentityConfig(normalized), 0o600); err != nil {
		return Identity{}, fmt.Errorf("writing identity %q: %w", normalized.Name, err)
	}
	return normalized, nil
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
	if id.Name != expected.Name || id.Host != expected.Host || id.Account != expected.Account {
		return fmt.Errorf("%w: identity %q changed from %s (%s) to %s (%s); retry the command",
			ErrIdentityChanged, b.Identity, expected.Host, expected.Account, id.Host, id.Account)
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

	idPath := s.IdentityPath(normalized.Name)
	idSnap, err := captureSnapshot(idPath)
	if err != nil {
		return Identity{}, err
	}
	if err := writeFileAtomic(idPath, renderIdentityConfig(normalized), 0o600); err != nil {
		return Identity{}, fmt.Errorf("writing identity %q: %w", normalized.Name, err)
	}

	b.Identity = normalized.Name
	b.Host = normalized.Host
	if err := s.applyBindingLocked(ctx, normalized, b, []fileSnapshot{idSnap}); err != nil {
		return Identity{}, err
	}
	return normalized, nil
}

func (s *Store) applyBindingLocked(ctx context.Context, id Identity, b Binding, priorSnaps []fileSnapshot) error {
	if b.Kind != ScopeDirectory && b.Kind != ScopeRepository {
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
	canonPath, err := CanonicalizeScopePath(b.Path)
	if err != nil {
		return errors.Join(err, restoreSnapshots(priorSnaps))
	}

	bindings, err := s.ListBindings()
	if err != nil {
		return errors.Join(err, restoreSnapshots(priorSnaps))
	}

	next := make([]Binding, 0, len(bindings)+1)
	for _, existing := range bindings {
		if existing.Kind == b.Kind && existing.Host == host && pathsEqual(isWindowsPlatform, existing.Path, canonPath) {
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

// UnsetBinding removes bindings matching (kind, scopePath) and optional host.
// If host is empty, bindings for all hosts at that scope are removed. Works
// even when scopePath no longer exists on disk.
func (s *Store) UnsetBinding(ctx context.Context, kind ScopeKind, scopePath, host string) ([]Binding, error) {
	if kind != ScopeDirectory && kind != ScopeRepository {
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
	canonPath, err := CanonicalizeFSPath(scopePath)
	if err != nil {
		return nil, err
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
		if b.Kind == kind && matchHost && pathsEqual(isWindowsPlatform, b.Path, canonPath) {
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
	return fmt.Errorf("%w: identity %q changed from %s (%s) to %s (%s); retry the command",
		ErrIdentityChanged, name, expected.Host, expected.Account, current.Host, current.Account)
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

	if err := os.Remove(idPath); err != nil && !os.IsNotExist(err) {
		var rbErr error
		if restoreGlobal != nil {
			rbErr = errors.Join(rbErr, restoreGlobal())
		}
		rbErr = errors.Join(rbErr, restoreSnapshots(rollbackSnaps))
		return Identity{}, nil, errors.Join(fmt.Errorf("removing identity %q: %w", name, err), rbErr)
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
			!pathsEqual(isWindowsPlatform, a[i].Path, b[i].Path) {
			return false
		}
	}
	return true
}

// commitBindingsLocked writes credentials/<host>.gitconfig and auth.gitconfig,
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
	for _, b := range next {
		activeHosts[b.Host] = true
	}

	credDir := filepath.Join(s.configDir, credentialsSubdir)
	var existingCredFiles []string
	if entries, err := os.ReadDir(credDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), gitconfigSuffix) {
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

	// 1. Write required per-host credential files BEFORE publishing auth.gitconfig.
	for host := range activeHosts {
		credPath := s.CredentialPath(host)
		if _, err := os.Stat(credPath); os.IsNotExist(err) {
			snaps = append(snaps, fileSnapshot{path: credPath, existed: false})
		}
		data := renderCredentialConfig(isWindowsPlatform, host, s.ghPath)
		if err := writeFileAtomic(credPath, data, 0o600); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("writing credential config for %s: %w", host, err), restoreSnapshots(snaps))
		}
	}

	// 2. Publish auth.gitconfig (or remove when 0 bindings remain).
	if len(next) == 0 {
		if err := os.Remove(s.AuthConfigPath()); err != nil && !os.IsNotExist(err) {
			return nil, nil, errors.Join(fmt.Errorf("removing auth.gitconfig: %w", err), restoreSnapshots(snaps))
		}
	} else {
		authData := renderAuthConfig(
			isWindowsPlatform,
			next,
			func(host string) string { return s.canonicalManagedPath(s.CredentialPath(host)) },
			func(name string) string { return s.canonicalManagedPath(s.IdentityPath(name)) },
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
	restoreGlobal, err := s.updateGlobalInclude(ctx, authCanon, len(next) > 0)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("updating global Git configuration: %w", err), restoreSnapshots(snaps))
	}

	// 4. Prune orphaned credential files ONLY AFTER auth.gitconfig and global config are live.
	for _, fileName := range existingCredFiles {
		host := strings.TrimSuffix(fileName, gitconfigSuffix)
		if !activeHosts[host] {
			if err := os.Remove(filepath.Join(credDir, fileName)); err != nil && !os.IsNotExist(err) {
				var rbErr error
				if restoreGlobal != nil {
					rbErr = errors.Join(rbErr, restoreGlobal())
				}
				rbErr = errors.Join(rbErr, restoreSnapshots(snaps))
				return nil, nil, errors.Join(fmt.Errorf("removing unused credential config %q: %w", fileName, err), rbErr)
			}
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
func (s *Store) updateGlobalInclude(ctx context.Context, authPath string, present bool) (func() error, error) {
	if s.globalIncludeUpdater != nil {
		if err := s.globalIncludeUpdater(ctx, authPath, present); err != nil {
			return nil, err
		}
		return func() error {
			return s.globalIncludeUpdater(ctx, authPath, !present)
		}, nil
	}

	state, err := s.inspectGlobalIncludeState(ctx, authPath)
	if err != nil {
		return nil, err
	}

	targetPath, err := s.resolveWritableGlobalConfigPath()
	if err != nil {
		return nil, err
	}
	canonTarget, err := CanonicalizeFSPath(targetPath)
	if err != nil {
		return nil, err
	}

	includeAlreadyLast := state.matchCount == 1 &&
		state.exactSingleMatch &&
		pathsEqual(isWindowsPlatform, state.singleMatchOrigin, canonTarget) &&
		state.lastMatchIdx > state.lastTrailingOverrideIdx
	if present && includeAlreadyLast {
		return nil, nil
	}
	if !present && state.matchCount == 0 {
		return nil, nil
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
			return nil, errors.Join(err, runUndo())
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
			return nil, errors.Join(err, runUndo())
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

	return runUndo, nil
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
			setGitEnglishLocale(unsetCmd)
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
	if s.globalGitConfig != "" {
		if _, err := os.Stat(s.globalGitConfig); os.IsNotExist(err) {
			return state, nil
		}
	}

	args := []string{"config"}
	if s.globalGitConfig != "" {
		args = append(args, "--file", s.globalGitConfig)
	} else {
		args = append(args, "--global")
	}
	args = append(args, "--show-origin", "--null", "--list")

	cmd, err := s.gitClient.Command(ctx, args...)
	if err != nil {
		return state, err
	}
	setGitEnglishLocale(cmd)
	out, err := cmd.Output()
	if err != nil {
		var gitErr *git.GitError
		if errors.As(err, &gitErr) && (gitErr.ExitCode == 1 || (gitErr.ExitCode == 128 && strings.Contains(strings.ToLower(gitErr.Stderr), "no such file"))) {
			return state, nil
		}
		return state, err
	}

	// Output format without --show-scope: <origin>\0<key>[\n<value>]\0
	parts := bytes.Split(out, []byte{0})
	entryIdx := 0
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

		// Any non-authPath credential.*, include.path, or includeif.*.path
		// entry appearing after auth.gitconfig can override gh's bindings.
		if !isAuthMatch &&
			(strings.HasPrefix(lowerKey, "credential.") ||
				lowerKey == "include.path" ||
				(strings.HasPrefix(lowerKey, "includeif.") && strings.HasSuffix(lowerKey, ".path"))) {
			state.lastTrailingOverrideIdx = entryIdx
		}
		entryIdx++
	}
	return state, nil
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
	home, err := os.UserHomeDir()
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
		if home, err := os.UserHomeDir(); err == nil && home != "" {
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
	return Identity{
		Name:    id.Name,
		Host:    host,
		Account: id.Account,
	}, nil
}
