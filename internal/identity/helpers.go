package identity

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/google/shlex"
)

// HelperEntry describes an active non-gh Git credential helper in system or
// global scope that gh's scoped credential config will neutralize inside bound
// scopes (while leaving unbound repositories untouched).
type HelperEntry struct {
	Scope  string `json:"scope"`
	Origin string `json:"origin"`
	Key    string `json:"key"`
	Value  string `json:"value"`
}

// HelperConflict describes a Git configuration entry that outranks gh's global
// conditional includes and would break or override a bound HTTPS identity.
type HelperConflict struct {
	Scope  string `json:"scope"`
	Origin string `json:"origin"`
	Key    string `json:"key"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

// HelperReport classifies effective Git credential configuration across the
// inspected scope(s).
type HelperReport struct {
	Blocking    []HelperConflict `json:"blocking,omitempty"`
	Overridable []HelperEntry    `json:"overridable,omitempty"`
}

// Clean reports whether no blocking conflicts or non-gh helpers were found.
func (r HelperReport) Clean() bool {
	return len(r.Blocking) == 0 && len(r.Overridable) == 0
}

// InspectOptions configures InspectCredentialHelpers.
type InspectOptions struct {
	Host       string
	Account    string
	ScopeDirs  []string
	GlobalOnly bool
}

type gitConfigListEntry struct {
	scope  string
	origin string
	key    string
	value  string
}

// InspectCredentialHelpers verifies Git >= 2.26 and inspects effective Git
// configuration across opts.ScopeDirs (for example the main checkout and all
// existing linked worktrees of a repository, or a target directory), excluding
// `gh`'s own managed files. When opts.GlobalOnly is true, inspection runs from
// an isolated empty directory with repository env vars cleared so unrelated
// local `.git/config` or cwd-specific includes never distort global helper checks.
func InspectCredentialHelpers(ctx context.Context, store *Store, gitClient *git.Client, opts InspectOptions) (HelperReport, error) {
	normHost, err := NormalizeHost(opts.Host)
	if err != nil {
		return HelperReport{}, err
	}
	if gitClient == nil {
		gitClient = &git.Client{}
	}
	if err := CheckGitVersion(ctx, gitClient); err != nil {
		return HelperReport{}, err
	}

	if opts.GlobalOnly {
		entries, err := listEffectiveGitConfigGlobalOnly(ctx, gitClient)
		if err != nil {
			return HelperReport{}, err
		}
		return classifyCredentialEntries(isWindowsPlatform, store, normHost, opts.Account, entries), nil
	}

	dirs := opts.ScopeDirs
	if len(dirs) == 0 {
		dirs = []string{""}
	}

	seenDirs := map[string]bool{}
	seenBlocking := map[string]bool{}
	seenOverridable := map[string]bool{}
	var report HelperReport

	for _, dir := range dirs {
		keyDir := dir
		if dir != "" {
			if canon, canonErr := CanonicalizeFSPath(dir); canonErr == nil {
				keyDir = canon
			}
		}
		if seenDirs[keyDir] {
			continue
		}
		seenDirs[keyDir] = true

		entries, err := listEffectiveGitConfig(ctx, gitClient, dir)
		if err != nil {
			return HelperReport{}, err
		}
		dirReport := classifyCredentialEntries(isWindowsPlatform, store, normHost, opts.Account, entries)
		for _, b := range dirReport.Blocking {
			k := b.Scope + "\x00" + b.Origin + "\x00" + b.Key + "\x00" + b.Value + "\x00" + b.Reason
			if !seenBlocking[k] {
				seenBlocking[k] = true
				report.Blocking = append(report.Blocking, b)
			}
		}
		for _, o := range dirReport.Overridable {
			k := o.Scope + "\x00" + o.Origin + "\x00" + o.Key + "\x00" + o.Value
			if !seenOverridable[k] {
				seenOverridable[k] = true
				report.Overridable = append(report.Overridable, o)
			}
		}
	}
	return report, nil
}

func listEffectiveGitConfig(ctx context.Context, gitClient *git.Client, dir string) ([]gitConfigListEntry, error) {
	gc := gitClient.Copy()
	gc.RepoDir = dir
	cmd, err := gc.Command(ctx, "config", "--includes", "--show-origin", "--show-scope", "--null", "--list")
	if err != nil {
		return nil, err
	}
	setGitEnglishLocale(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspecting effective Git configuration: %w", err)
	}
	return parseGitConfigNullList(out, dir), nil
}

// listEffectiveGitConfigGlobalOnly inspects system/global/command Git config
// outside any Git repository by running inside a fresh empty temp directory
// with repository discovery env vars and GIT_CONFIG unset, GIT_CEILING_DIRECTORIES
// pinned, and any relative GIT_CONFIG_GLOBAL/GIT_CONFIG_SYSTEM resolved against
// the caller's working directory before switching into the temp directory.
func listEffectiveGitConfigGlobalOnly(ctx context.Context, gitClient *git.Client) ([]gitConfigListEntry, error) {
	emptyDir, err := os.MkdirTemp("", "gh-git-global-only-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = os.RemoveAll(emptyDir)
	}()

	cwd, _ := os.Getwd()

	gc := gitClient.Copy()
	gc.RepoDir = emptyDir
	cmd, err := gc.Command(ctx, "config", "--includes", "--show-origin", "--show-scope", "--null", "--list")
	if err != nil {
		return nil, err
	}
	setGitEnglishLocale(cmd)
	base := cmd.Env
	filtered := make([]string, 0, len(base)+1)
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			switch strings.ToUpper(k) {
			case "GIT_CONFIG", "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_CEILING_DIRECTORIES":
				continue
			case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM":
				if v != "" && !filepath.IsAbs(v) && cwd != "" && !(isWindowsPlatform && strings.EqualFold(v, "NUL")) {
					entry = k + "=" + filepath.Join(cwd, v)
				}
			}
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "GIT_CEILING_DIRECTORIES="+filepath.Dir(emptyDir))
	cmd.Env = filtered

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspecting global Git configuration: %w", err)
	}
	return parseGitConfigNullList(out, emptyDir), nil
}

// parseGitConfigNullList parses output from
// `git config --includes --show-origin --show-scope --null --list`, where each
// record consists of three NUL-terminated tokens:
//
//	<scope>\0<origin>\0<key>[\n<value>]\0
//
// Relative file origins (such as "file:.git/config") are resolved against dir
// and canonicalized so findings deduplicate cleanly across linked worktrees.
func parseGitConfigNullList(data []byte, dir string) []gitConfigListEntry {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	var entries []gitConfigListEntry
	for i := 0; i+2 < len(parts); i += 3 {
		scope := string(parts[i])
		origin := cleanOrigin(string(parts[i+1]), dir)
		kv := string(parts[i+2])
		if scope == "" && origin == "" && kv == "" {
			continue
		}
		key, val, _ := strings.Cut(kv, "\n")
		entries = append(entries, gitConfigListEntry{
			scope:  strings.ToLower(scope),
			origin: origin,
			key:    key,
			value:  val,
		})
	}
	return entries
}

func cleanOrigin(raw, dir string) string {
	p, ok := strings.CutPrefix(raw, "file:")
	if !ok {
		return raw
	}
	if !filepath.IsAbs(p) && dir != "" {
		p = dir + string(filepath.Separator) + p
	}
	if canon, err := CanonicalizeFSPath(p); err == nil {
		return canon
	}
	return p
}

type credKeyMatchKind int

const (
	credMatchNone credKeyMatchKind = iota
	credMatchWildcard
	credMatchHost
	credMatchPath
)

type credKeyMatch struct {
	attr string // "helper" or "username"
	kind credKeyMatchKind
}

func matchCredentialKeyForHost(key, host string) credKeyMatch {
	if !strings.HasPrefix(key, "credential.") {
		return credKeyMatch{}
	}
	rest := key[len("credential."):]
	if rest == "helper" || rest == "username" {
		return credKeyMatch{attr: rest, kind: credMatchWildcard}
	}
	lastDot := strings.LastIndexByte(rest, '.')
	if lastDot <= 0 {
		return credKeyMatch{}
	}
	attr := rest[lastDot+1:]
	if attr != "helper" && attr != "username" {
		return credKeyMatch{}
	}
	pattern := rest[:lastDot]
	kind := classifyCredentialURLPattern(pattern, host)
	if kind == credMatchNone {
		return credKeyMatch{}
	}
	return credKeyMatch{attr: attr, kind: kind}
}

func classifyCredentialURLPattern(pattern, host string) credKeyMatchKind {
	raw := strings.TrimSpace(pattern)
	if raw == "" {
		return credMatchNone
	}
	if strings.EqualFold(raw, "https://") {
		return credMatchWildcard
	}
	if !strings.Contains(raw, "://") {
		// Bare host, wildcard host, or host/path pattern (for example "github.com",
		// "*.ghe.com", "gist.*.ghe.com", or "github.com/org").
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return credMatchNone
	}
	if u.Scheme != "" && !strings.EqualFold(u.Scheme, "https") {
		return credMatchNone
	}
	if port := u.Port(); port != "" {
		n, portErr := strconv.Atoi(port)
		if portErr != nil || n != 443 {
			return credMatchNone
		}
	}
	h := strings.ToLower(u.Hostname())
	if h == "" {
		if strings.Trim(u.Path, "/") == "" && u.User == nil {
			return credMatchWildcard
		}
		return credMatchNone
	}
	if !credentialHostMatches(h, host) {
		return credMatchNone
	}
	// A non-empty path (other than "/") or embedded userinfo is path/user-scoped.
	if strings.Trim(u.Path, "/") != "" || u.User != nil {
		return credMatchPath
	}
	return credMatchHost
}

// credentialHostMatches implements Git urlmatch host matching for exact host
// equality and wildcard host labels (such as "*.ghe.com" matching
// "tenant.ghe.com" and "gist.*.ghe.com" matching "gist.team.ghe.com").
func credentialHostMatches(patternHost, targetHost string) bool {
	if patternHost == targetHost {
		return true
	}
	if !strings.Contains(patternHost, "*") {
		return false
	}
	pLabels := strings.Split(patternHost, ".")
	tLabels := strings.Split(targetHost, ".")
	if len(pLabels) != len(tLabels) {
		return false
	}
	for i := range pLabels {
		if pLabels[i] == "*" {
			if tLabels[i] == "" {
				return false
			}
			continue
		}
		if pLabels[i] != tLabels[i] {
			return false
		}
	}
	return true
}

func isHighPrecedenceScope(scope string) bool {
	return scope == "local" || scope == "worktree" || scope == "command"
}

func isAuthIncludeEntry(store *Store, e gitConfigListEntry) bool {
	if store == nil || !strings.EqualFold(e.key, "include.path") {
		return false
	}
	authCanon, err := CanonicalizeFSPath(store.AuthConfigPath())
	if err != nil {
		return false
	}
	resolved := resolveIncludePath(filepath.Dir(e.origin), e.value)
	return pathsEqual(isWindowsPlatform, resolved, authCanon)
}

func classifyCredentialEntries(isWindows bool, store *Store, targetHost, account string, entries []gitConfigListEntry) HelperReport {
	hosts := []string{targetHost}
	if gistHost, ok := GistCredentialHost(targetHost); ok {
		hosts = append(hosts, gistHost)
	}

	seenBlocking := map[string]bool{}
	seenOverridable := map[string]bool{}
	var combined HelperReport
	for _, h := range hosts {
		r := classifyCredentialEntriesForHost(isWindows, store, h, account, entries)
		for _, b := range r.Blocking {
			k := b.Scope + "\x00" + b.Origin + "\x00" + b.Key + "\x00" + b.Value + "\x00" + b.Reason
			if !seenBlocking[k] {
				seenBlocking[k] = true
				combined.Blocking = append(combined.Blocking, b)
			}
		}
		for _, o := range r.Overridable {
			k := o.Scope + "\x00" + o.Origin + "\x00" + o.Key + "\x00" + o.Value
			if !seenOverridable[k] {
				seenOverridable[k] = true
				combined.Overridable = append(combined.Overridable, o)
			}
		}
	}
	return combined
}

func classifyCredentialEntriesForHost(isWindows bool, store *Store, host, account string, entries []gitConfigListEntry) HelperReport {
	var report HelperReport

	sawManagedAuth := false

	// Global/system helpers BEFORE auth.gitconfig are tracked separately by
	// wildcard/host vs path-scoped URL context so a path-specific empty
	// `helper =` reset never clears host-wide helpers for the rest of the host.
	var preManagedGlobalHelpers []gitConfigListEntry
	preManagedPathHelpers := map[string][]gitConfigListEntry{}

	// Global/system helpers and usernames AFTER auth.gitconfig outrank gh's include.
	var postManagedGlobalHelpers []gitConfigListEntry
	sawPostManagedGlobalHelper := false
	var lastPostManagedGlobalUsername *gitConfigListEntry

	// High-precedence (local/worktree/command) helper chains and usernames.
	var highHelperChain []gitConfigListEntry
	sawHighHelper := false
	var lastHighUsername *gitConfigListEntry

	// Post-include or high-precedence path-scoped helpers, resets, and usernames.
	pathHelpers := map[string][]gitConfigListEntry{}
	pathHelperResets := map[string]gitConfigListEntry{}
	pathUsernames := map[string]gitConfigListEntry{}

	for _, e := range entries {
		if store != nil && (store.IsManagedOrigin(e.origin) || isAuthIncludeEntry(store, e)) {
			sawManagedAuth = true
			// When gh's managed credentials/<host>.gitconfig already applies
			// and resets credential.<host>.helper in this scope, pre-include
			// global helpers for host were already consented to and overridden.
			if store.IsManagedOrigin(e.origin) {
				if m := matchCredentialKeyForHost(e.key, host); m.attr == "helper" && m.kind == credMatchHost && strings.TrimSpace(e.value) == "" {
					preManagedGlobalHelpers = nil
					clear(preManagedPathHelpers)
				}
			}
			continue
		}
		m := matchCredentialKeyForHost(e.key, host)
		if m.kind == credMatchNone {
			continue
		}

		if m.kind == credMatchPath {
			if isHighPrecedenceScope(e.scope) || sawManagedAuth {
				if m.attr == "helper" {
					if strings.TrimSpace(e.value) == "" {
						pathHelpers[e.key] = nil
						pathHelperResets[e.key] = e
					} else {
						delete(pathHelperResets, e.key)
						pathHelpers[e.key] = append(pathHelpers[e.key], e)
					}
				} else {
					pathUsernames[e.key] = e
				}
			} else if m.attr == "helper" {
				// Pre-include global/system path-scoped helpers are tracked
				// independently from host-wide helpers so a path-specific
				// empty reset only clears that path context.
				if strings.TrimSpace(e.value) == "" {
					preManagedPathHelpers[e.key] = nil
				} else {
					preManagedPathHelpers[e.key] = append(preManagedPathHelpers[e.key], e)
				}
			}
			continue
		}

		if isHighPrecedenceScope(e.scope) {
			if m.attr == "helper" {
				sawHighHelper = true
				if strings.TrimSpace(e.value) == "" {
					highHelperChain = nil
				} else {
					highHelperChain = append(highHelperChain, e)
				}
			} else if m.attr == "username" {
				ev := e
				lastHighUsername = &ev
			}
			continue
		}

		// system or global scope (wildcard or host-scoped).
		if sawManagedAuth {
			if m.attr == "helper" {
				sawPostManagedGlobalHelper = true
				if strings.TrimSpace(e.value) == "" {
					postManagedGlobalHelpers = nil
				} else {
					postManagedGlobalHelpers = append(postManagedGlobalHelpers, e)
				}
			} else if m.attr == "username" {
				ev := e
				lastPostManagedGlobalUsername = &ev
			}
			continue
		}

		if m.attr == "helper" {
			if strings.TrimSpace(e.value) == "" {
				preManagedGlobalHelpers = nil
				clear(preManagedPathHelpers)
			} else {
				preManagedGlobalHelpers = append(preManagedGlobalHelpers, e)
			}
		}
	}

	// Post-include or high-precedence path-scoped helpers, resets, and usernames block bindings.
	pathHelperKeys := make([]string, 0, len(pathHelpers)+len(pathHelperResets))
	seenPathKey := map[string]bool{}
	for k := range pathHelpers {
		if !seenPathKey[k] {
			seenPathKey[k] = true
			pathHelperKeys = append(pathHelperKeys, k)
		}
	}
	for k := range pathHelperResets {
		if !seenPathKey[k] {
			seenPathKey[k] = true
			pathHelperKeys = append(pathHelperKeys, k)
		}
	}
	slices.Sort(pathHelperKeys)
	for _, k := range pathHelperKeys {
		if resetEntry, hasReset := pathHelperResets[k]; hasReset {
			report.Blocking = append(report.Blocking, HelperConflict{
				Scope:  resetEntry.scope,
				Origin: resetEntry.origin,
				Key:    resetEntry.key,
				Value:  resetEntry.value,
				Reason: "path-scoped credential helper reset overrides gh bindings",
			})
			continue
		}
		for _, e := range pathHelpers[k] {
			if isGHHelperValue(isWindows, e.value) {
				continue
			}
			report.Blocking = append(report.Blocking, HelperConflict{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    e.key,
				Value:  e.value,
				Reason: "path-scoped credential helper overrides gh bindings",
			})
		}
	}

	pathUsernameKeys := make([]string, 0, len(pathUsernames))
	for k := range pathUsernames {
		pathUsernameKeys = append(pathUsernameKeys, k)
	}
	slices.Sort(pathUsernameKeys)
	for _, k := range pathUsernameKeys {
		e := pathUsernames[k]
		val := strings.TrimSpace(e.value)
		if val == "" || account == "" || !strings.EqualFold(val, account) {
			report.Blocking = append(report.Blocking, HelperConflict{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    e.key,
				Value:  e.value,
				Reason: "path-scoped credential username overrides gh bindings",
			})
		}
	}

	// Global/system helpers or resets appearing AFTER auth.gitconfig outrank gh's include.
	if sawPostManagedGlobalHelper {
		if len(postManagedGlobalHelpers) == 0 {
			for _, e := range slices.Backward(entries) {
				if store != nil && (store.IsManagedOrigin(e.origin) || isAuthIncludeEntry(store, e)) {
					break
				}
				m := matchCredentialKeyForHost(e.key, host)
				if !isHighPrecedenceScope(e.scope) && m.attr == "helper" && m.kind != credMatchPath && strings.TrimSpace(e.value) == "" {
					report.Blocking = append(report.Blocking, HelperConflict{
						Scope:  e.scope,
						Origin: e.origin,
						Key:    e.key,
						Value:  e.value,
						Reason: fmt.Sprintf("%s credential helper reset after gh include overrides gh bindings", e.scope),
					})
					break
				}
			}
		} else {
			for _, e := range postManagedGlobalHelpers {
				if !isGHHelperValue(isWindows, e.value) {
					report.Blocking = append(report.Blocking, HelperConflict{
						Scope:  e.scope,
						Origin: e.origin,
						Key:    e.key,
						Value:  e.value,
						Reason: fmt.Sprintf("%s credential helper after gh include overrides gh bindings", e.scope),
					})
				}
			}
		}
	}

	// Conflicting or empty global/system username AFTER auth.gitconfig blocks gh's bound account.
	if lastPostManagedGlobalUsername != nil {
		val := strings.TrimSpace(lastPostManagedGlobalUsername.value)
		if val == "" || account == "" || !strings.EqualFold(val, account) {
			report.Blocking = append(report.Blocking, HelperConflict{
				Scope:  lastPostManagedGlobalUsername.scope,
				Origin: lastPostManagedGlobalUsername.origin,
				Key:    lastPostManagedGlobalUsername.key,
				Value:  lastPostManagedGlobalUsername.value,
				Reason: fmt.Sprintf("%s credential username after gh include overrides gh's bound account", lastPostManagedGlobalUsername.scope),
			})
		}
	}

	// High-precedence (local/worktree/command) helpers outrank global includes.
	if sawHighHelper {
		if len(highHelperChain) == 0 {
			for _, e := range slices.Backward(entries) {
				if store != nil && store.IsManagedOrigin(e.origin) {
					continue
				}
				m := matchCredentialKeyForHost(e.key, host)
				if isHighPrecedenceScope(e.scope) && m.attr == "helper" && m.kind != credMatchPath && strings.TrimSpace(e.value) == "" {
					report.Blocking = append(report.Blocking, HelperConflict{
						Scope:  e.scope,
						Origin: e.origin,
						Key:    e.key,
						Value:  e.value,
						Reason: fmt.Sprintf("%s credential helper reset overrides gh's global include", e.scope),
					})
					break
				}
			}
		} else {
			for _, e := range highHelperChain {
				if !isGHHelperValue(isWindows, e.value) {
					report.Blocking = append(report.Blocking, HelperConflict{
						Scope:  e.scope,
						Origin: e.origin,
						Key:    e.key,
						Value:  e.value,
						Reason: fmt.Sprintf("%s credential helper overrides gh's global include", e.scope),
					})
				}
			}
		}
	}

	// Conflicting or empty high-precedence username overrides or clears bound identity username.
	if lastHighUsername != nil {
		val := strings.TrimSpace(lastHighUsername.value)
		if val == "" || account == "" || !strings.EqualFold(val, account) {
			report.Blocking = append(report.Blocking, HelperConflict{
				Scope:  lastHighUsername.scope,
				Origin: lastHighUsername.origin,
				Key:    lastHighUsername.key,
				Value:  lastHighUsername.value,
				Reason: fmt.Sprintf("%s credential username overrides gh's bound account", lastHighUsername.scope),
			})
		}
	}

	// Remaining active non-gh helpers in system/global scope BEFORE auth.gitconfig are overridable.
	for _, e := range preManagedGlobalHelpers {
		if isGHHelperValue(isWindows, e.value) {
			continue
		}
		report.Overridable = append(report.Overridable, HelperEntry{
			Scope:  e.scope,
			Origin: e.origin,
			Key:    e.key,
			Value:  e.value,
		})
	}
	prePathKeys := make([]string, 0, len(preManagedPathHelpers))
	for k := range preManagedPathHelpers {
		prePathKeys = append(prePathKeys, k)
	}
	slices.Sort(prePathKeys)
	for _, k := range prePathKeys {
		for _, e := range preManagedPathHelpers[k] {
			if isGHHelperValue(isWindows, e.value) {
				continue
			}
			report.Overridable = append(report.Overridable, HelperEntry{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    e.key,
				Value:  e.value,
			})
		}
	}

	return report
}

// FormatHelperDisplay returns a redacted, secret-safe label for a Git
// credential helper value. Inline shell helpers ("!...") are never echoed,
// option-like first tokens ("-..." or "...=...") are replaced with a generic
// label, arguments are stripped, and URL userinfo is removed.
func FormatHelperDisplay(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "(empty reset)"
	}
	if strings.HasPrefix(v, "!") {
		return "custom shell helper"
	}
	var tok string
	if parts, err := shlex.Split(v); err == nil && len(parts) > 0 {
		tok = parts[0]
	} else if fields := strings.Fields(v); len(fields) > 0 {
		tok = fields[0]
	}
	if tok == "" || strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
		return "custom credential helper"
	}
	if strings.Contains(tok, "://") {
		if u, err := url.Parse(tok); err == nil && u.Scheme != "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			return u.String()
		}
		return "custom credential helper"
	}
	if strings.Contains(tok, "@") {
		return "custom credential helper"
	}
	return tok
}

// SanitizeCredentialKey removes any URL userinfo (such as user:pass@) and query
// parameters from a Git credential config key before displaying it to the user.
func SanitizeCredentialKey(key string) string {
	if !strings.HasPrefix(key, "credential.") {
		return key
	}
	rest := key[len("credential."):]
	lastDot := strings.LastIndexByte(rest, '.')
	if lastDot <= 0 {
		return key
	}
	pattern := rest[:lastDot]
	attr := rest[lastDot+1:]
	if !strings.ContainsAny(pattern, "@?#") {
		return key
	}
	hadScheme := strings.Contains(pattern, "://")
	parseInput := pattern
	if !hadScheme {
		parseInput = "https://" + pattern
	}
	u, err := url.Parse(parseInput)
	if err != nil {
		return "credential.<redacted-url>." + attr
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	sanitized := u.String()
	if !hadScheme {
		sanitized = strings.TrimPrefix(sanitized, "https://")
	}
	return "credential." + sanitized + "." + attr
}

// SanitizeRemoteURL removes embedded credentials, query parameters, and
// fragments from a Git remote URL before displaying or serializing it.
// Standard passwordless "git@" SSH user prefixes are preserved for readability.
func SanitizeRemoteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "<redacted-url>"
		}
		if u.User != nil {
			_, hasPass := u.User.Password()
			if strings.EqualFold(u.Scheme, "ssh") && !hasPass && u.User.Username() == "git" {
				u.User = url.User("git")
			} else {
				u.User = nil
			}
		}
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	// Strip query parameters and fragments from SCP-style remotes too.
	if qIdx := strings.IndexAny(trimmed, "?#"); qIdx >= 0 {
		trimmed = trimmed[:qIdx]
	}
	head := trimmed
	if slashIdx := strings.IndexByte(head, '/'); slashIdx >= 0 {
		head = head[:slashIdx]
	}
	// In SCP syntax "[userinfo@]host:path", split on the last '@' before the
	// host-terminating ':' (with no '/' before it) so userinfo containing '@'
	// or ':' is stripped while preserving '@' inside repository paths.
	if lastColon := strings.LastIndexByte(head, ':'); lastColon > 0 {
		if lastAt := strings.LastIndexByte(head[:lastColon], '@'); lastAt >= 0 {
			userPart := trimmed[:lastAt]
			if userPart == "git" {
				return trimmed
			}
			return trimmed[lastAt+1:]
		}
	}
	return trimmed
}
