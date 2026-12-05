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

func validateGitDirPath(p string) error {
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

// resolveSymlinksPhysical resolves existing ancestors physically before
// appending missing path components.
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
