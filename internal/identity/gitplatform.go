package identity

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/google/shlex"
)

// setGitEnglishLocale pins Git's diagnostic message locale to C while leaving
// LC_CTYPE untouched so non-ASCII paths remain valid UTF-8 and stderr checks
// are independent of the operator's locale.
func setGitEnglishLocale(cmd *git.Command) {
	base := cmd.Env
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if isWindowsPlatform {
				if strings.EqualFold(k, "LC_ALL") || strings.EqualFold(k, "LC_MESSAGES") || strings.EqualFold(k, "LANGUAGE") {
					continue
				}
			} else if k == "LC_ALL" || k == "LC_MESSAGES" || k == "LANGUAGE" {
				continue
			}
		}
		out = append(out, entry)
	}
	out = append(out, "LC_MESSAGES=C", "LANGUAGE=C")
	cmd.Env = out
}

// isolateGitFileConfigCmd isolates a `git config --file <path>` subprocess
// from ambient system, global, and environment Git configuration so reading or
// editing a specific Git config file still succeeds even if auth.gitconfig or
// another included file is corrupted.
func isolateGitFileConfigCmd(cmd *git.Command, emptyDir string) {
	setGitEnglishLocale(cmd)
	base := cmd.Env
	out := make([]string, 0, len(base)+5)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && isIsolatedGitEnvKey(k) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"HOME="+emptyDir,
		"XDG_CONFIG_HOME="+emptyDir,
	)
	if isWindowsPlatform {
		out = append(out, "USERPROFILE="+emptyDir)
	}
	cmd.Env = out
}

func isIsolatedGitEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	switch upper {
	case "GIT_CONFIG", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
		"HOME", "XDG_CONFIG_HOME":
		return true
	case "USERPROFILE", "HOMEDRIVE", "HOMEPATH":
		return isWindowsPlatform
	}
	return strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_")
}

// formatIncludeIfDirective builds the Git includeIf condition string using
// "gitdir:" on Unix and "gitdir/i:" on Windows.
func formatIncludeIfDirective(isWindows bool, pattern string) string {
	if isWindows {
		return "gitdir/i:" + pattern
	}
	return "gitdir:" + pattern
}

// formatGitHelperCommand builds the Git credential.helper value that invokes
// ghPath as `auth git-credential`. On Windows, backslashes are converted to
// forward slashes before POSIX single-quoting so Git for Windows' sh.exe
// parses paths containing spaces or apostrophes reliably.
func formatGitHelperCommand(isWindows bool, ghPath string) string {
	if isWindows {
		ghPath = strings.ReplaceAll(ghPath, `\`, "/")
	}
	return "!" + posixSingleQuote(ghPath) + " auth git-credential"
}

// formatGitSSHCommand builds the Git core.sshCommand / GIT_SSH_COMMAND value
// that invokes ghPath as `auth git-ssh`.
func formatGitSSHCommand(isWindows bool, ghPath string) string {
	if isWindows {
		ghPath = strings.ReplaceAll(ghPath, `\`, "/")
	}
	return posixSingleQuote(ghPath) + " auth git-ssh"
}

// FormatGitSSHCommand formats ghPath as a Git core.sshCommand / GIT_SSH_COMMAND
// string for the current operating system, normalizing any "." or ".." path
// segments in the parent directory without dereferencing binary symlinks.
func FormatGitSSHCommand(ghPath string) string {
	return formatGitSSHCommand(isWindowsPlatform, normalizeGhPath(ghPath))
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// normalizeUnixPath cleans a Unix path and removes trailing slashes except
// for the root "/".
func normalizeUnixPath(p string) string {
	cleaned := path.Clean(p)
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

// normalizeWindowsPath converts backslashes to forward slashes, cleans path
// segments, uppercases ASCII drive letters (c:/... -> C:/...), and trims
// trailing slashes except for a drive root (C:/).
func normalizeWindowsPath(p string) string {
	slashed := strings.ReplaceAll(p, `\`, "/")
	isUNC := strings.HasPrefix(slashed, "//")
	cleaned := path.Clean(slashed)
	if isUNC && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	if len(cleaned) >= 2 && cleaned[1] == ':' && cleaned[0] >= 'a' && cleaned[0] <= 'z' {
		cleaned = strings.ToUpper(cleaned[:1]) + cleaned[1:]
	}
	if len(cleaned) == 2 && cleaned[1] == ':' {
		return cleaned + "/"
	}
	if len(cleaned) > 3 && cleaned[1] == ':' && cleaned[2] == '/' {
		cleaned = strings.TrimRight(cleaned, "/")
	} else if !isUNC && cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

// normalizeGitPath formats a path for storage in Git config and scope matching.
func normalizeGitPath(isWindows bool, p string) string {
	if isWindows {
		return normalizeWindowsPath(p)
	}
	return normalizeUnixPath(p)
}

// validateGitDirPath rejects characters that break Git config files or
// includeIf wildmatch patterns. It is called only for scope paths written into
// [includeIf ...] directives.
func validateGitDirPath(isWindows bool, p string) error {
	if p == "" {
		return errors.New("scope path cannot be empty")
	}
	check := p
	if isWindows {
		check = strings.ReplaceAll(check, `\`, "/")
	} else if strings.ContainsRune(check, '\\') {
		return fmt.Errorf("scope path %q cannot contain backslashes", p)
	}
	for i := 0; i < len(check); i++ {
		c := check[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("scope path %q contains control characters unsupported by Git config", p)
		}
	}
	if strings.ContainsAny(check, "*?[]") {
		return fmt.Errorf("scope path %q contains characters unsupported by Git includeIf patterns", p)
	}
	return nil
}

// CanonicalizeScopePath resolves symlinks and on-disk casing and validates that
// the resulting path is safe for Git includeIf gitdir patterns.
func CanonicalizeScopePath(p string) (string, error) {
	canon, err := CanonicalizeFSPath(p)
	if err != nil {
		return "", err
	}
	if err := validateGitDirPath(isWindowsPlatform, canon); err != nil {
		return "", err
	}
	return canon, nil
}

// pathsEqual compares two normalized Git paths using case-insensitive matching
// on Windows and exact matching on Unix.
func pathsEqual(isWindows bool, a, b string) bool {
	na := normalizeGitPath(isWindows, a)
	nb := normalizeGitPath(isWindows, b)
	if isWindows {
		return strings.EqualFold(na, nb)
	}
	return na == nb
}

// pathIsWithin reports whether candidate is equal to or nested inside dir at
// a clean path-segment boundary.
func pathIsWithin(isWindows bool, candidate, dir string) bool {
	c := normalizeGitPath(isWindows, candidate)
	d := normalizeGitPath(isWindows, dir)
	if pathsEqual(isWindows, c, d) {
		return true
	}
	if d == "/" {
		return strings.HasPrefix(c, "/")
	}
	prefix := d
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if isWindows {
		return len(c) >= len(prefix) && strings.EqualFold(c[:len(prefix)], prefix)
	}
	return strings.HasPrefix(c, prefix)
}

// pathDepth counts the number of non-empty path segments in a normalized path
// so directory bindings can be ordered from shallowest to deepest.
func pathDepth(isWindows bool, p string) int {
	n := normalizeGitPath(isWindows, p)
	trimmed := strings.Trim(n, "/")
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "/"))
}

// directoryIncludePatterns returns the gitdir includeIf patterns for a
// directory binding, matching repositories and their linked worktrees under dir
// while excluding bare repositories and submodules.
func directoryIncludePatterns(isWindows bool, dir string) []string {
	n := normalizeGitPath(isWindows, dir)
	var base string
	if strings.HasSuffix(n, "/") {
		base = n
	} else {
		base = n + "/"
	}
	return []string{
		formatIncludeIfDirective(isWindows, base+"**/.git"),
		formatIncludeIfDirective(isWindows, base+"**/.git/worktrees/*"),
	}
}

// repositoryIncludePatterns returns the gitdir includeIf patterns for a
// repository's common Git directory and all of its linked worktrees.
func repositoryIncludePatterns(isWindows bool, commonDir string) []string {
	n := normalizeGitPath(isWindows, commonDir)
	return []string{
		formatIncludeIfDirective(isWindows, n),
		formatIncludeIfDirective(isWindows, n+"/worktrees/*"),
	}
}

// isGHHelperValue reports whether a Git credential.helper value invokes plain
// `gh auth git-credential` with no extra arguments, comments, or shell
// chaining operators.
func isGHHelperValue(isWindows bool, raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "!") {
		return false
	}
	cmdStr := strings.TrimSpace(trimmed[1:])
	if cmdStr == "" || hasUnquotedShellMeta(cmdStr) {
		return false
	}
	if isWindows {
		cmdStr = normalizeWindowsShellPathEscapes(cmdStr)
	}
	tokens, err := shlex.Split(cmdStr)
	if err != nil || len(tokens) != 3 {
		return false
	}
	exe := tokens[0]
	if isWindows {
		exe = strings.ReplaceAll(exe, `\`, "/")
	}
	base := path.Base(exe)
	isGHExe := base == "gh"
	if isWindows {
		isGHExe = strings.EqualFold(base, "gh") || strings.EqualFold(base, "gh.exe")
	}
	if !isGHExe {
		return false
	}
	return tokens[1] == "auth" && tokens[2] == "git-credential"
}

// IsGHGitSSHCommand reports whether raw invokes plain `gh auth git-ssh` with
// no extra arguments, comments, or shell chaining operators.
func IsGHGitSSHCommand(raw string) bool {
	return isGHGitSSHValue(isWindowsPlatform, raw)
}

// isGHGitSSHValue reports whether a Git core.sshCommand / GIT_SSH_COMMAND value
// invokes plain `gh auth git-ssh` with no extra arguments, comments, or shell
// chaining operators.
func isGHGitSSHValue(isWindows bool, raw string) bool {
	cmdStr := strings.TrimSpace(raw)
	if cmdStr == "" || hasUnquotedShellMeta(cmdStr) {
		return false
	}
	if isWindows {
		cmdStr = normalizeWindowsSSHCommandEscapes(cmdStr)
	}
	tokens, err := shlex.Split(cmdStr)
	if err != nil || len(tokens) != 3 {
		return false
	}
	return isGHGitSSHTokens(isWindows, tokens)
}

// normalizeWindowsSSHCommandEscapes converts Windows path backslashes to
// forward slashes for POSIX shlex tokenization while preserving single-quoted
// literals, quote escapes, and unquoted shell-escaped spaces (such as
// `C:/Program\ Files/OpenSSH/ssh.exe`).
func normalizeWindowsSSHCommandEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			b.WriteByte(c)
			continue
		}
		if inDouble {
			if c == '\\' {
				if i+1 < len(s) && s[i+1] == '"' {
					b.WriteByte('\\')
					b.WriteByte('"')
					i++
					continue
				}
				b.WriteByte('/')
				continue
			}
			if c == '"' {
				inDouble = false
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\'':
			inSingle = true
			b.WriteByte(c)
		case '"':
			inDouble = true
			b.WriteByte(c)
		case '\\':
			if i+1 < len(s) && (s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\'' || s[i+1] == '"') {
				b.WriteByte('\\')
				b.WriteByte(s[i+1])
				i++
				continue
			}
			b.WriteByte('/')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isGHGitSSHTokens(isWindows bool, tokens []string) bool {
	if len(tokens) < 3 {
		return false
	}
	exe := tokens[0]
	if isWindows {
		exe = strings.ReplaceAll(exe, `\`, "/")
	}
	base := path.Base(exe)
	isGHExe := base == "gh"
	if isWindows {
		isGHExe = strings.EqualFold(base, "gh") || strings.EqualFold(base, "gh.exe")
	}
	if !isGHExe {
		return false
	}
	// Detect `gh auth git-ssh` even if extra flags appear between tokens.
	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i] == "auth" && tokens[i+1] == "git-ssh" {
			return true
		}
	}
	return false
}

// hasUnquotedShellMeta reports whether s contains unquoted shell comments (#)
// or shell control/expansion operators that would run more than a single plain
// command invocation.
func hasUnquotedShellMeta(s string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
				continue
			}
			if c == '`' || c == '$' {
				return true
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '#', ';', '&', '|', '`', '$', '<', '>', '(', ')', '\n', '\r':
			return true
		}
	}
	return false
}

func normalizeWindowsShellPathEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && (i+1 >= len(s) || (s[i+1] != '\'' && s[i+1] != '"')) {
			b.WriteByte('/')
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// resolveSymlinksPhysical resolves symlinks physically without lexically
// collapsing ".." across symlinks before EvalSymlinks runs. For deleted paths
// (such as `gh auth use --unset --directory <deleted>`), it resolves the
// deepest existing ancestor physically and appends the remaining segments.
// On macOS, it also resolves the exact on-disk casing so gh matches Git's
// realpath behavior on case-insensitive APFS volumes.
func resolveSymlinksPhysical(p string) (string, error) {
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = wd + string(filepath.Separator) + p
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolveOnDiskCase(resolved), nil
	}

	vol := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, vol)
	sep := string(filepath.Separator)
	rawParts := strings.FieldsFunc(rest, func(r rune) bool {
		if isWindowsPlatform {
			return r == '/' || r == '\\'
		}
		return r == '/'
	})

	cur := vol + sep
	if vol != "" && strings.HasPrefix(rest, sep+sep) {
		cur = vol
	}
	var tail []string
	missing := false
	for _, seg := range rawParts {
		if seg == "." {
			continue
		}
		if missing {
			tail = append(tail, seg)
			continue
		}
		candidate := filepath.Join(cur, seg)
		if seg == ".." {
			candidate = cur + sep + ".."
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			cur = resolved
			continue
		}
		missing = true
		tail = append(tail, seg)
	}
	cur = resolveOnDiskCase(cur)
	if len(tail) == 0 {
		return cur, nil
	}
	parts := append([]string{cur}, tail...)
	return filepath.Clean(filepath.Join(parts...)), nil
}

// resolveOnDiskCase resolves exact on-disk directory entry casing on macOS so
// a path passed as "/Users/alice/work" matches "/Users/alice/Work" just like
// Git's realpath. On Linux and Windows this is a no-op (Windows uses gitdir/i:).
func resolveOnDiskCase(p string) string {
	if runtime.GOOS != "darwin" || !filepath.IsAbs(p) {
		return p
	}
	cleaned := filepath.Clean(p)
	if cleaned == "/" {
		return "/"
	}
	segments := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	cur := "/"
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		entries, err := os.ReadDir(cur)
		if err != nil {
			cur = filepath.Join(cur, seg)
			continue
		}
		matched := ""
		for _, e := range entries {
			if e.Name() == seg {
				matched = e.Name()
				break
			}
			if matched == "" && strings.EqualFold(e.Name(), seg) {
				matched = e.Name()
			}
		}
		if matched == "" {
			matched = seg
		}
		cur = filepath.Join(cur, matched)
	}
	return cur
}
