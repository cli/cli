package identity

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/git"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
)

const (
	minGitMajor      = 2
	minGitMinor      = 26
	minOwnerGitMajor = 2
	minOwnerGitMinor = 36
)

// RepoScope describes a validated, non-bare, non-submodule Git repository
// family (main checkout and all linked worktrees).
type RepoScope struct {
	CommonDir        string
	MainWorktreeRoot string
	WorktreePaths    []string
}

// SSHTranslator maps SSH remote URLs (for example ~/.ssh/config Host aliases)
// to their canonical GitHub host URL. It matches go-gh's ssh.Translator.
type SSHTranslator interface {
	Translate(u *url.URL) *url.URL
}

// SSHRemote describes a Git remote configured with an SSH URL for a target host.
type SSHRemote struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Host string `json:"host"`
}

// HTTPSRemote describes an HTTPS remote with URL userinfo removed.
type HTTPSRemote struct {
	Name string
	URL  string
	Host string
}

// CheckGitVersion verifies that the installed Git executable is at least 2.26,
// which is required for `git config --show-scope`.
func CheckGitVersion(ctx context.Context, gitClient *git.Client) error {
	return checkGitMinVersion(ctx, gitClient, minGitMajor, minGitMinor, ErrUnsupportedGitVersion)
}

// CheckGitVersionForOwner verifies that the installed Git executable is at
// least 2.36, which is required for `includeIf "hasconfig:remote.*.url:..."`
// owner bindings.
func CheckGitVersionForOwner(ctx context.Context, gitClient *git.Client) error {
	return checkGitMinVersion(ctx, gitClient, minOwnerGitMajor, minOwnerGitMinor, ErrUnsupportedGitVersionForOwner)
}

func checkGitMinVersion(ctx context.Context, gitClient *git.Client, minMajor, minMinor int, sentinel error) error {
	cmd, err := gitClient.Command(ctx, "--version")
	if err != nil {
		return err
	}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("checking Git version: %w", err)
	}
	major, minor, ok := parseGitVersion(string(out))
	if !ok {
		return fmt.Errorf("%w: could not parse %q", sentinel, strings.TrimSpace(string(out)))
	}
	if major < minMajor || (major == minMajor && minor < minMinor) {
		return fmt.Errorf("%w (found Git %d.%d)", sentinel, major, minor)
	}
	return nil
}

// parseGitVersion parses major and minor version numbers from `git --version`
// output (for example "git version 2.46.0" or "git version 2.45.2.windows.1").
func parseGitVersion(raw string) (int, int, bool) {
	fields := strings.FieldsSeq(raw)
	for f := range fields {
		if len(f) == 0 || f[0] < '0' || f[0] > '9' {
			continue
		}
		parts := strings.Split(f, ".")
		if len(parts) < 2 {
			continue
		}
		major, err1 := strconv.Atoi(parts[0])
		minor, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			return major, minor, true
		}
	}
	return 0, 0, false
}

type rawRepoRevParse struct {
	inRepo            bool
	isBare            bool
	hasSuperproject   bool
	isModuleSubmodule bool
	commonDir         string
	gitDir            string
	mainWorktreeRoot  string
}

func isDotGitBase(p string) bool {
	base := filepath.Base(p)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(base, ".git")
	}
	return base == ".git"
}

func probeGitRepo(ctx context.Context, gitClient *git.Client, dir string) (rawRepoRevParse, error) {
	gc := gitClient.Copy()
	gc.RepoDir = dir

	cmd, err := gc.Command(ctx, "rev-parse", "--git-common-dir", "--git-dir", "--is-bare-repository", "--show-superproject-working-tree")
	if err != nil {
		return rawRepoRevParse{}, err
	}
	// Git uses exit status 128 for both normal outside-repository discovery misses
	// and fatal errors (invalid GIT_DIR, dubious ownership, malformed config).
	// Force C locale and check the English diagnostic because Git exposes no
	// narrower exit code to distinguish them.
	setGitEnglishLocale(cmd)
	out, err := cmd.Output()
	if err != nil {
		var gitErr *git.GitError
		if errors.As(err, &gitErr) && gitErr.ExitCode == 128 &&
			strings.Contains(strings.ToLower(gitErr.Stderr), "not a git repository (or any") {
			return rawRepoRevParse{inRepo: false}, nil
		}
		return rawRepoRevParse{}, err
	}

	lines := splitPreservingEmpty(string(out))
	if len(lines) < 3 || len(lines) > 4 || lines[0] == "" || lines[1] == "" ||
		(lines[2] != "true" && lines[2] != "false") ||
		(len(lines) == 4 && !filepath.IsAbs(lines[3])) {
		return rawRepoRevParse{}, fmt.Errorf("unexpected `git rev-parse` output in %s", dir)
	}

	resolveRel := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		if !filepath.IsAbs(p) && dir != "" {
			p = dir + string(filepath.Separator) + p
		}
		return CanonicalizeFSPath(p)
	}

	commonDir, err := resolveRel(lines[0])
	if err != nil {
		return rawRepoRevParse{}, err
	}
	gitDir, err := resolveRel(lines[1])
	if err != nil {
		return rawRepoRevParse{}, err
	}
	isBare := lines[2] == "true"
	if !isBare && commonDir != "" && !isDotGitBase(commonDir) {
		// Linked worktrees of a bare repository report --is-bare-repository=false
		// even though their common repository config has core.bare=true.
		if bareCommon, bareErr := isCommonConfigBare(ctx, gitClient, commonDir); bareErr == nil && bareCommon {
			isBare = true
		}
	}
	superproject := ""
	if len(lines) == 4 {
		superproject = lines[3]
	}
	hasSuperproject := superproject != ""
	isModuleSubmodule := isSubmoduleGitDir(commonDir) || isSubmoduleGitDir(gitDir)

	// Set mainWorktreeRoot only when commonDir is a standard "<root>/.git"
	// directory so ScopeProvider matches Git's `gitdir:<dir>/**/.git` rules
	// cleanly and never splits from Git on --separate-git-dir repos or
	// bare-repository linked worktrees.
	var mainRoot string
	if !isBare && !isModuleSubmodule && isDotGitBase(commonDir) {
		mainRoot = normalizeGitPath(filepath.Dir(commonDir))
	}

	return rawRepoRevParse{
		inRepo:            true,
		isBare:            isBare,
		hasSuperproject:   hasSuperproject,
		isModuleSubmodule: isModuleSubmodule,
		commonDir:         commonDir,
		gitDir:            gitDir,
		mainWorktreeRoot:  mainRoot,
	}, nil
}

func isCommonConfigBare(ctx context.Context, gitClient *git.Client, commonDir string) (bool, error) {
	cfgPath := filepath.Join(filepath.FromSlash(commonDir), "config")
	if _, err := os.Stat(cfgPath); err != nil {
		return false, err
	}
	cmd, err := gitClient.Command(ctx, "config", "--file", cfgPath, "--bool", "--get", "core.bare")
	if err != nil {
		return false, err
	}
	setGitEnglishLocale(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "true"), nil
}

func splitPreservingEmpty(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func isSubmoduleGitDir(canonPath string) bool {
	lower := strings.ToLower(canonPath)
	return strings.Contains(lower, "/.git/modules/") || strings.HasSuffix(lower, "/.git/modules")
}

// ResolveRepoScope inspects dir and returns the repository family's canonical
// common Git directory, main worktree root, and all existing linked worktrees.
// It rejects non-repositories, bare repositories, and Git submodules.
func ResolveRepoScope(ctx context.Context, gitClient *git.Client, dir string) (*RepoScope, error) {
	probe, err := probeGitRepo(ctx, gitClient, dir)
	if err != nil {
		return nil, err
	}
	if !probe.inRepo {
		return nil, ErrNotGitRepository
	}
	if probe.isBare {
		return nil, ErrBareRepository
	}
	if probe.hasSuperproject || probe.isModuleSubmodule {
		return nil, ErrSubmodule
	}
	if err := validateGitDirPath(probe.commonDir); err != nil {
		return nil, err
	}

	worktrees, err := listWorktreePaths(ctx, gitClient, dir)
	if err != nil {
		return nil, err
	}
	if len(worktrees) == 0 && probe.mainWorktreeRoot != "" {
		worktrees = []string{probe.mainWorktreeRoot}
	}
	return &RepoScope{
		CommonDir:        probe.commonDir,
		MainWorktreeRoot: probe.mainWorktreeRoot,
		WorktreePaths:    worktrees,
	}, nil
}

func listWorktreePaths(ctx context.Context, gitClient *git.Client, dir string) ([]string, error) {
	gc := gitClient.Copy()
	gc.RepoDir = dir

	worktrees, err := gc.Worktrees(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing Git worktrees: %w", err)
	}

	var paths []string
	for _, wt := range worktrees {
		if wt.Path == "" || wt.Bare || wt.Prunable {
			continue
		}
		if _, statErr := os.Stat(wt.Path); statErr != nil {
			continue
		}
		if canon, canonErr := CanonicalizeFSPath(wt.Path); canonErr == nil {
			paths = append(paths, canon)
		}
	}
	return paths, nil
}

// ValidateDirectoryScope verifies that dir exists, is a directory, and is not
// inside an existing Git working tree, returning its canonical path.
func ValidateDirectoryScope(ctx context.Context, gitClient *git.Client, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("directory path cannot be empty")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("inspecting directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", dir)
	}
	canon, err := CanonicalizeScopePath(dir)
	if err != nil {
		return "", err
	}

	probe, err := probeGitRepo(ctx, gitClient, canon)
	if err != nil {
		return "", err
	}
	if probe.inRepo {
		return "", fmt.Errorf("%w: %s", ErrDirectoryInsideRepo, canon)
	}
	return canon, nil
}

const (
	maxChildRepoWalkDepth = 4
	maxChildRepoCount     = 64
)

var skippedChildWalkDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".cache":       true,
	"vendor":       true,
}

func searchableChildDir(entry os.DirEntry) bool {
	return entry.Type()&os.ModeSymlink == 0 && entry.IsDir() && !skippedChildWalkDirs[entry.Name()]
}

// ChildRepoDiscovery reports child Git repository scope directories found
// under a directory tree and whether the bounded scan skipped any subtrees.
type ChildRepoDiscovery struct {
	ScopeDirs []string
	Partial   bool
}

// DiscoverChildRepoScopeDirs performs a bounded, non-symlink-following walk
// beneath rootDir to find existing child Git repositories (including nested
// standalone repositories and their linked worktrees) so credential-helper
// inspection catches gitdir-conditional includes and repo-local overrides when
// binding a directory scope. Only real ".git" directories are treated as child
// repositories; stale ".git" files, symlinked ".git" entries, and external
// linked worktrees are skipped without descending into them.
func DiscoverChildRepoScopeDirs(ctx context.Context, gitClient *git.Client, rootDir string) ChildRepoDiscovery {
	if rootDir == "" {
		return ChildRepoDiscovery{}
	}
	var (
		res       ChildRepoDiscovery
		repoCount int
		seen      = map[string]bool{}
	)
	addDir := func(p string) {
		canon := p
		if c, err := CanonicalizeFSPath(p); err == nil {
			canon = c
		}
		if !seen[canon] {
			seen[canon] = true
			res.ScopeDirs = append(res.ScopeDirs, canon)
		}
	}

	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if ctx.Err() != nil {
			res.Partial = true
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			res.Partial = true
			return
		}
		for _, entry := range entries {
			if !searchableChildDir(entry) {
				continue
			}
			if repoCount >= maxChildRepoCount {
				res.Partial = true
				return
			}
			child := filepath.Join(dir, entry.Name())
			if dotGitInfo, statErr := os.Lstat(filepath.Join(child, ".git")); statErr == nil {
				if !dotGitInfo.IsDir() {
					// Skip gitfiles (linked worktrees or stale .git files) and
					// symlinked .git entries without descending into them.
					continue
				}
				repoCount++
				addDir(child)
				if worktrees, wtErr := listWorktreePaths(ctx, gitClient, child); wtErr == nil {
					for _, wt := range worktrees {
						addDir(wt)
					}
				}
				// Continue scanning subdirectories of standalone repositories so
				// nested standalone repositories (e.g. work/outer/nested/.git)
				// are also inspected; skippedChildWalkDirs excludes ".git".
			}
			if depth >= maxChildRepoWalkDepth {
				// The child's repository was inspected. Only deeper searchable
				// directories mean the depth bound omitted work.
				childEntries, err := os.ReadDir(child)
				if err != nil || slices.ContainsFunc(childEntries, searchableChildDir) {
					res.Partial = true
				}
				continue
			}
			walk(child, depth+1)
		}
	}

	walk(filepath.FromSlash(rootDir), 1)
	return res
}

// DetectSSHRemotes inspects repository remotes (fetch and push URLs) at repoDir
// using translator and returns any SSH remotes targeting host (including
// ssh.github.com:443, gist.<host>, and ~/.ssh/config aliases).
func DetectSSHRemotes(ctx context.Context, gitClient *git.Client, repoDir, host string, translator SSHTranslator) ([]SSHRemote, error) {
	normHost, err := NormalizeHost(host)
	if err != nil {
		return nil, err
	}
	gistHost, hasGist := GistCredentialHost(normHost)

	remotes, err := readRepoRemotes(ctx, gitClient, repoDir)
	if err != nil {
		return nil, err
	}

	seen := map[SSHRemote]bool{}
	var matches []SSHRemote
	for _, r := range remotes {
		u, parseErr := git.ParseURL(r.url)
		if parseErr != nil || u.Scheme != "ssh" {
			continue
		}
		translated := u
		if tr := translator.Translate(u); tr != nil {
			translated = tr
		}
		remoteHost := normalizeSSHRemoteHost(translated.Hostname())
		if remoteHost == "" {
			continue
		}
		if remoteHost != normHost && (!hasGist || remoteHost != gistHost) {
			continue
		}
		entry := SSHRemote{
			Name: r.name,
			URL:  r.url,
			Host: remoteHost,
		}
		if seen[entry] {
			continue
		}
		seen[entry] = true
		matches = append(matches, entry)
	}
	slices.SortFunc(matches, func(a, b SSHRemote) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.URL, b.URL)
	})
	return matches, nil
}

// DetectHTTPSUsernameConflicts returns HTTPS fetch and push remotes whose
// explicit username differs from account on host or its managed gist host.
// Matching usernames and x-access-token are allowed, ignoring case.
func DetectHTTPSUsernameConflicts(ctx context.Context, gitClient *git.Client, repoDir, host, account string) ([]HTTPSRemote, error) {
	normHost, err := NormalizeHost(host)
	if err != nil {
		return nil, err
	}
	gistHost, hasGist := GistCredentialHost(normHost)
	remotes, err := readRepoRemotes(ctx, gitClient, repoDir)
	if err != nil {
		return nil, err
	}

	seen := map[HTTPSRemote]bool{}
	var conflicts []HTTPSRemote
	for _, remote := range remotes {
		u, err := git.ParseURL(remote.url)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User == nil {
			continue
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.Atoi(port); err != nil || n != 443 {
				continue
			}
		}
		remoteHost := strings.ToLower(u.Hostname())
		if remoteHost != normHost && (!hasGist || remoteHost != gistHost) {
			continue
		}
		username := u.User.Username()
		if username == "" || strings.EqualFold(username, account) || strings.EqualFold(username, "x-access-token") {
			continue
		}
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		conflict := HTTPSRemote{
			Name: remote.name,
			URL:  u.String(),
			Host: remoteHost,
		}
		if !seen[conflict] {
			seen[conflict] = true
			conflicts = append(conflicts, conflict)
		}
	}
	slices.SortFunc(conflicts, func(a, b HTTPSRemote) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.URL, b.URL)
	})
	return conflicts, nil
}

// RepoRemoteHosts returns the unique normalized hostnames configured on
// remotes (fetch and push URLs) of the repository at repoDir, translating SSH
// aliases via translator.
func RepoRemoteHosts(ctx context.Context, gitClient *git.Client, repoDir string, translator SSHTranslator) ([]string, error) {
	remotes, err := readRepoRemotes(ctx, gitClient, repoDir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, r := range remotes {
		u, parseErr := git.ParseURL(r.url)
		if parseErr != nil {
			continue
		}
		if u.Scheme == "ssh" {
			if tr := translator.Translate(u); tr != nil {
				u = tr
			}
		}
		h := strings.ToLower(u.Hostname())
		if u.Scheme == "ssh" {
			h = normalizeSSHRemoteHost(h)
		} else if port := u.Port(); port != "" {
			if n, convErr := strconv.Atoi(port); convErr != nil || !strings.EqualFold(u.Scheme, "https") || n != 443 {
				h = net.JoinHostPort(h, port)
			}
		}
		if h != "" {
			seen[h] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// sshOver443Host returns GitHub's official SSH-over-443 endpoint hostname
// ("ssh.github.com" or "ssh.<tenant>.ghe.com") for canonical host, if one exists.
func sshOver443Host(host string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "github.com" || ghauth.IsTenancy(h) {
		return "ssh." + h, true
	}
	return "", false
}

// normalizeSSHRemoteHost maps GitHub's official SSH-over-443 hostnames (such
// as ssh.github.com and ssh.<tenant>.ghe.com) back to their canonical host.
func normalizeSSHRemoteHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return ""
	}
	if stripped, ok := strings.CutPrefix(h, "ssh."); ok {
		if _, has443 := sshOver443Host(stripped); has443 {
			return stripped
		}
	}
	return h
}

type rawRemoteEntry struct {
	name string
	url  string
}

// readRepoRemotes reads raw remote URLs directly from `git remote -v` rather
// than git.Client.Remotes because git.ParseURL strips explicit SSH ports (such
// as :443 and :2222), rewrites SCP URLs, and Client.Remotes retains only one
// push URL per remote.
func readRepoRemotes(ctx context.Context, gitClient *git.Client, repoDir string) ([]rawRemoteEntry, error) {
	gc := gitClient.Copy()
	gc.RepoDir = repoDir
	cmd, err := gc.Command(ctx, "remote", "-v")
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("reading Git remotes: %w", err)
	}
	var entries []rawRemoteEntry
	for rawLine := range bytes.SplitSeq(out, []byte("\n")) {
		line := strings.TrimSpace(string(rawLine))
		if line == "" {
			continue
		}
		name, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if idx := strings.LastIndex(rest, " ("); idx > 0 {
			rest = strings.TrimSpace(rest[:idx])
		}
		if name != "" && rest != "" {
			entries = append(entries, rawRemoteEntry{name: name, url: rest})
		}
	}
	return entries, nil
}

// ExtractGitPathOwner extracts and normalizes the repository owner from a Git
// HTTPS URL path (such as "/my-org/repo.git" or "my-org/repo.git"). Returns
// ("", false) unless the path has a valid owner segment followed by a non-empty
// repository segment.
func ExtractGitPathOwner(rawPath string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(rawPath), "/")
	if trimmed == "" {
		return "", false
	}
	ownerSeg, rest, hasSlash := strings.Cut(trimmed, "/")
	if !hasSlash || strings.Trim(rest, "/") == "" {
		return "", false
	}
	norm, err := NormalizeOwner(ownerSeg)
	if err != nil {
		return "", false
	}
	return norm, true
}

// RepoHTTPSRemoteOwners returns the sorted unique normalized repository owners
// across all HTTPS fetch remotes (`remote.<name>.url`, excluding `pushurl` to
// match Git's `hasconfig:remote.*.url:`) targeting host in repoDir. Non-HTTPS
// remotes and remotes using a non-default port (anything other than omitted or
// :443) are ignored.
func RepoHTTPSRemoteOwners(ctx context.Context, gitClient *git.Client, repoDir, host string) ([]string, error) {
	normHost, err := NormalizeHost(host)
	if err != nil {
		return nil, err
	}
	urls, err := readRepoFetchRemoteURLs(ctx, gitClient, repoDir)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var owners []string
	for _, rawURL := range urls {
		u, parseErr := git.ParseURL(rawURL)
		if parseErr != nil || !strings.EqualFold(u.Scheme, "https") {
			continue
		}
		if port := u.Port(); port != "" {
			if n, convErr := strconv.Atoi(port); convErr != nil || n != 443 {
				continue
			}
		}
		if !strings.EqualFold(u.Hostname(), normHost) {
			continue
		}
		owner, ok := ExtractGitPathOwner(u.Path)
		if !ok {
			continue
		}
		if _, exists := seen[owner]; exists {
			continue
		}
		seen[owner] = struct{}{}
		owners = append(owners, owner)
	}
	slices.Sort(owners)
	return owners, nil
}

// isSSH443Host reports whether h is GitHub's official SSH-over-443 endpoint
// (ssh.github.com or ssh.<tenant>.ghe.com).
func isSSH443Host(h string) bool {
	stripped, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(h)), "ssh.")
	if !ok {
		return false
	}
	_, has443 := sshOver443Host(stripped)
	return has443
}

// isAllowedSSHRemotePort checks explicit ports on ssh:// and git+ssh:// URLs
// BEFORE git.ParseURL strips ports: omitted and :22 are allowed on normal
// hosts, and :443 is allowed ONLY on ssh.github.com and ssh.<tenant>.ghe.com.
func isAllowedSSHRemotePort(rawURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if !strings.HasPrefix(lower, "ssh://") && !strings.HasPrefix(lower, "git+ssh://") {
		// SCP-style URLs cannot carry an explicit port.
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	port := parsed.Port()
	if port == "" {
		return true
	}
	n, convErr := strconv.Atoi(port)
	if convErr != nil {
		return false
	}
	if n == 22 {
		return true
	}
	return n == 443 && isSSH443Host(parsed.Hostname())
}

// RepoSSHRemoteOwners returns the sorted unique normalized repository owners
// across all SSH fetch remotes (`remote.<name>.url`, excluding `pushurl` to
// match Git's `hasconfig:remote.*.url:`) targeting host, ssh.<host> (for
// github.com and *.ghe.com tenancies), or sshHost in repoDir. Arbitrary
// ~/.ssh/config aliases and aliases from other bindings are not matched so
// owner discovery stays strictly aligned with Git's rendered hasconfig rules.
// Remotes using non-default ports (anything other than omitted/:22, or :443 on
// ssh.github.com / ssh.<tenant>.ghe.com) are ignored.
func RepoSSHRemoteOwners(ctx context.Context, gitClient *git.Client, repoDir, host, sshHost string) ([]string, error) {
	urls, err := readRepoFetchRemoteURLs(ctx, gitClient, repoDir)
	if err != nil {
		return nil, err
	}
	return RepoSSHRemoteOwnersForURLs(urls, host, sshHost)
}

// RepoSSHRemoteOwnersForURLs extracts the sorted unique normalized repository
// owners from pre-read SSH fetch remote URLs matching ONLY host, ssh.<host>
// (for github.com and *.ghe.com tenancies), or sshHost (matching Git's
// ownerSSHIncludePatterns for a single binding).
func RepoSSHRemoteOwnersForURLs(urls []string, host, sshHost string) ([]string, error) {
	normHost, err := NormalizeHost(host)
	if err != nil {
		return nil, err
	}
	allowedHosts := map[string]struct{}{
		normHost: {},
	}
	if ssh443, ok := sshOver443Host(normHost); ok {
		allowedHosts[ssh443] = struct{}{}
	}
	if trimmed := strings.TrimSpace(sshHost); trimmed != "" {
		allowedHosts[strings.ToLower(trimmed)] = struct{}{}
	}

	seen := map[string]struct{}{}
	var owners []string
	for _, rawURL := range urls {
		if !isAllowedSSHRemotePort(rawURL) {
			continue
		}
		u, parseErr := git.ParseURL(rawURL)
		if parseErr != nil || u.Scheme != "ssh" {
			continue
		}
		if _, matched := allowedHosts[strings.ToLower(u.Hostname())]; !matched {
			continue
		}
		owner, ok := ExtractGitPathOwner(u.Path)
		if !ok {
			continue
		}
		if _, exists := seen[owner]; exists {
			continue
		}
		seen[owner] = struct{}{}
		owners = append(owners, owner)
	}
	slices.Sort(owners)
	return owners, nil
}

// CollectBindingScopeDirs collects the filesystem directories that should be
// inspected for a set of bindings on host (worktree paths for repository
// bindings, and directory + non-overridden child repositories for directory
// bindings), plus whether any owner binding was present.
func CollectBindingScopeDirs(ctx context.Context, gitClient *git.Client, bindings, allBindings []Binding, host string) (scopeDirs []string, hasOwner bool) {
	for _, b := range bindings {
		switch b.Kind {
		case ScopeOwner:
			hasOwner = true
		case ScopeRepository:
			repoDir := b.Path
			if filepath.Base(repoDir) == ".git" {
				repoDir = filepath.Dir(repoDir)
			}
			if _, statErr := os.Stat(repoDir); statErr != nil {
				continue
			}
			if repoScope, scopeErr := ResolveRepoScope(ctx, gitClient, repoDir); scopeErr == nil && len(repoScope.WorktreePaths) > 0 {
				scopeDirs = append(scopeDirs, repoScope.WorktreePaths...)
			} else {
				scopeDirs = append(scopeDirs, repoDir)
			}
		case ScopeDirectory:
			if _, statErr := os.Stat(b.Path); statErr != nil {
				continue
			}
			scopeDirs = append(scopeDirs, b.Path)
			scopeDirs = append(scopeDirs, FilterChildRepoScopeDirs(ctx, gitClient, allBindings, host, b.Path, DiscoverChildRepoScopeDirs(ctx, gitClient, b.Path).ScopeDirs)...)
		}
	}
	return scopeDirs, hasOwner
}

// FilterChildRepoScopeDirs returns those childDirs beneath dirScopePath that
// are not already governed for host by a more specific repository or deeper
// directory binding in bindings.
func FilterChildRepoScopeDirs(ctx context.Context, gitClient *git.Client, bindings []Binding, host, dirScopePath string, childDirs []string) []string {
	var out []string
	for _, childDir := range childDirs {
		if HasMoreSpecificBinding(ctx, gitClient, bindings, host, dirScopePath, childDir) {
			continue
		}
		out = append(out, childDir)
	}
	return out
}

// readRepoFetchRemoteURLs reads configured `remote.<name>.url` fetch URLs for
// repoDir (matching Git's `hasconfig:remote.*.url:`).
func readRepoFetchRemoteURLs(ctx context.Context, gitClient *git.Client, repoDir string) ([]string, error) {
	gc := gitClient.Copy()
	gc.RepoDir = repoDir
	cmd, err := gc.Command(ctx, "config", "--null", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil, err
	}
	setGitEnglishLocale(cmd)
	out, err := cmd.Output()
	if err != nil {
		var gitErr *git.GitError
		if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("reading Git remote URLs: %w", err)
	}
	var urls []string
	for record := range bytes.SplitSeq(out, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		_, val, ok := strings.Cut(string(record), "\n")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if val != "" {
			urls = append(urls, val)
		}
	}
	return urls, nil
}
