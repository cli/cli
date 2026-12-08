package identity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/env"
)

// setGitEnglishLocale pins diagnostic messages without changing LC_CTYPE.
func setGitEnglishLocale(cmd *git.Command) {
	base := cmd.Env
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (env.KeysEqual(key, "LC_ALL") || env.KeysEqual(key, "LC_MESSAGES") || env.KeysEqual(key, "LANGUAGE")) {
			continue
		}
		out = append(out, entry)
	}
	cmd.Env = append(out, "LC_MESSAGES=C", "LANGUAGE=C")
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
	if runtime.GOOS == "windows" {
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
		return runtime.GOOS == "windows"
	}
	return strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_")
}

func formatIncludeIfDirective(pattern string) string {
	return gitDirCondition + pattern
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
	if err := validateScopePathPlatform(p); err != nil {
		return err
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("scope path %q contains control characters unsupported by Git config", p)
		}
	}
	if strings.ContainsAny(p, "*?[]") {
		return fmt.Errorf("scope path %q contains characters unsupported by Git includeIf patterns", p)
	}
	return nil
}

// CanonicalizeScopePath resolves native filesystem paths and validates them for
// Git includeIf gitdir patterns.
func CanonicalizeScopePath(p string) (string, error) {
	canon, err := CanonicalizeFSPath(p)
	if err != nil {
		return "", err
	}
	if err := validateGitDirPath(canon); err != nil {
		return "", err
	}
	return canon, nil
}

func pathsEqual(a, b string) bool {
	return compareGitPaths(normalizeGitPath(a), normalizeGitPath(b)) == 0
}

func pathIsWithin(candidate, dir string) bool {
	relative, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(candidate))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func pathDepth(p string) int {
	trimmed := strings.Trim(normalizeGitPath(p), "/")
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "/"))
}

func directoryIncludePatterns(dir string) []string {
	base := normalizeGitPath(dir)
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return []string{
		formatIncludeIfDirective(base + "**/.git"),
		formatIncludeIfDirective(base + "**/.git/worktrees/*"),
	}
}

func repositoryIncludePatterns(commonDir string) []string {
	path := normalizeGitPath(commonDir)
	return []string{
		formatIncludeIfDirective(path),
		formatIncludeIfDirective(path + "/worktrees/*"),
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
	volume := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, volume)
	separator := string(filepath.Separator)
	parts := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || r == rune(filepath.Separator)
	})
	current := volume + separator
	if volume != "" && strings.HasPrefix(rest, separator+separator) {
		current = volume
	}
	var tail []string
	missing := false
	for _, part := range parts {
		if part == "." {
			continue
		}
		if missing {
			tail = append(tail, part)
			continue
		}
		candidate := filepath.Join(current, part)
		if part == ".." {
			candidate = current + separator + ".."
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			current = resolved
			continue
		}
		missing = true
		tail = append(tail, part)
	}
	current = resolveOnDiskCase(current)
	return filepath.Clean(filepath.Join(append([]string{current}, tail...)...)), nil
}

// resolveOnDiskCase matches Git's realpath casing on case-insensitive macOS
// volumes. Other platforms use their native comparison rules.
func resolveOnDiskCase(p string) string {
	if runtime.GOOS != "darwin" || !filepath.IsAbs(p) {
		return p
	}
	current := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(filepath.Clean(p), "/"), "/") {
		if part == "" {
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			current = filepath.Join(current, part)
			continue
		}
		matched := ""
		for _, entry := range entries {
			if entry.Name() == part {
				matched = entry.Name()
				break
			}
			if matched == "" && strings.EqualFold(entry.Name(), part) {
				matched = entry.Name()
			}
		}
		if matched == "" {
			matched = part
		}
		current = filepath.Join(current, matched)
	}
	return current
}
