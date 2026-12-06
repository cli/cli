package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/google/shlex"
)

// sshDisallowedShellChars are shell metacharacters rejected in underlying
// core.sshCommand / GIT_SSH_COMMAND values because `gh auth git-ssh` executes
// the underlying SSH binary directly without a shell.
const (
	sshDisallowedShellChars = "$`;&|<>\r\n"

	// sshArgTakingFlags lists OpenSSH single-character flags that consume an
	// argument (per ssh(1)).
	sshArgTakingFlags = "BbcDEeFIiJLlmOoPpQRSWw"
)

// SSHConfigIssue describes a blocking or warning SSH configuration entry that
// conflicts with `gh`'s scoped SSH routing (`credentials/ssh.gitconfig`).
type SSHConfigIssue struct {
	Scope  string `json:"scope"`
	Origin string `json:"origin"`
	Key    string `json:"key"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

// SSHConfigReport summarizes compatibility checks from InspectSSHConfig.
type SSHConfigReport struct {
	Blocking []SSHConfigIssue `json:"blocking,omitempty"`
}

// Clean reports whether no blocking SSH configuration issues were found.
func (r SSHConfigReport) Clean() bool {
	return len(r.Blocking) == 0
}

// InspectSSHOptions configures InspectSSHConfig.
type InspectSSHOptions struct {
	ScopeDirs  []string
	GlobalOnly bool
	EnvLookup  func(string) (string, bool)
}

// IsSupportedSSHVariant reports whether variant is compatible with `gh auth
// git-ssh` (empty, "auto", or "ssh").
func IsSupportedSSHVariant(variant string) bool {
	switch strings.ToLower(strings.TrimSpace(variant)) {
	case "", "auto", "ssh":
		return true
	default:
		return false
	}
}

// ParseUnderlyingSSHCommand validates and tokenizes an underlying SSH command
// (from core.sshCommand, GIT_SSH_COMMAND, or GH_IDENTITY_SSH_COMMAND),
// rejecting shell metacharacters, recursive `gh auth git-ssh` invocations,
// positional destinations, or dangling option flags missing their operand.
func ParseUnderlyingSSHCommand(raw string) ([]string, error) {
	return parseUnderlyingSSHCommandFor(isWindowsPlatform, raw)
}

func parseUnderlyingSSHCommandFor(isWindows bool, raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("SSH command is empty")
	}
	if strings.ContainsAny(trimmed, sshDisallowedShellChars) {
		return nil, errors.New("SSH command contains shell operators unsupported by `gh auth git-ssh`")
	}
	parseTarget := trimmed
	if isWindows {
		parseTarget = normalizeWindowsSSHCommandEscapes(parseTarget)
	}
	tokens, err := shlex.Split(parseTarget)
	if err != nil {
		return nil, fmt.Errorf("invalid SSH command syntax: %w", err)
	}
	if len(tokens) == 0 || strings.TrimSpace(tokens[0]) == "" {
		return nil, errors.New("SSH command is empty")
	}
	if strings.Contains(tokens[0], "=") || strings.HasPrefix(tokens[0], "-") {
		return nil, errors.New("SSH command must start with an executable path, not an environment assignment or flag")
	}
	resolvedExe, err := validateSSHExecutablePath(isWindows, tokens[0])
	if err != nil {
		return nil, err
	}
	tokens[0] = resolvedExe
	if isGHGitSSHTokens(isWindows, tokens) {
		return nil, errors.New("SSH command recursively invokes `gh auth git-ssh`")
	}
	if err := validateUnderlyingSSHPrefix(tokens[1:]); err != nil {
		return nil, err
	}
	return tokens, nil
}

// validateSSHExecutablePath rejects known non-OpenSSH Plink binaries and
// relative executable paths containing a path separator (such as "./ssh" or
// "bin/ssh") so an untrusted repository checkout cannot hijack execution from
// cwd. Leading "~/" is expanded safely against gitUserHomeDir and verified to
// be absolute.
func validateSSHExecutablePath(isWindows bool, exe string) (string, error) {
	resolved := exe
	if strings.ContainsAny(exe, `/\`) {
		if strings.HasPrefix(exe, "~/") || (isWindows && strings.HasPrefix(exe, `~\`)) {
			home, err := gitUserHomeDir()
			if err != nil || home == "" {
				return "", errors.New("SSH command executable path cannot expand `~/`")
			}
			expanded := filepath.Join(home, filepath.FromSlash(exe[2:]))
			if !isAbsoluteSSHPath(isWindows, expanded) {
				return "", errors.New("SSH command executable path must be absolute or a bare executable name")
			}
			resolved = expanded
		} else if !isAbsoluteSSHPath(isWindows, exe) {
			return "", errors.New("SSH command executable path cannot be a relative path")
		}
	}
	base := strings.ToLower(path.Base(strings.ReplaceAll(resolved, `\`, "/")))
	switch base {
	case "plink", "plink.exe", "tortoiseplink", "tortoiseplink.exe":
		return "", fmt.Errorf("SSH executable %q is unsupported; `gh auth git-ssh` requires an OpenSSH-compatible client", base)
	}
	return resolved, nil
}

func isAbsoluteSSHPath(isWindows bool, p string) bool {
	if !isWindows {
		return strings.HasPrefix(p, "/")
	}
	if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
		return true
	}
	return strings.HasPrefix(p, "//") || strings.HasPrefix(p, `\\`)
}

// validateUnderlyingSSHPrefix verifies that prefixArgs contains only valid
// OpenSSH options with complete operands and no positional destination or `--`
// terminator that would corrupt Git's SSH destination and remote command.
func validateUnderlyingSSHPrefix(prefixArgs []string) error {
	for i := 0; i < len(prefixArgs); i++ {
		arg := prefixArgs[i]
		if arg == "--" {
			return errors.New("SSH command cannot contain a `--` terminator")
		}
		if !strings.HasPrefix(arg, "-") || len(arg) == 1 {
			return errors.New("SSH command cannot include a positional destination argument")
		}
		flags := arg[1:]
		consumesNext := false
		for j := 0; j < len(flags); j++ {
			if strings.IndexByte(sshArgTakingFlags, flags[j]) >= 0 {
				if j+1 == len(flags) {
					consumesNext = true
				}
				break
			}
		}
		if consumesNext {
			if i+1 >= len(prefixArgs) {
				return fmt.Errorf("SSH command option %q is missing its argument", arg)
			}
			i++
		}
	}
	return nil
}

// recognizedSSHExecutables lists executable basenames safe to display in
// diagnostics without risking echoing secret env assignments or arbitrary tokens.
var recognizedSSHExecutables = map[string]bool{
	"ssh":               true,
	"ssh.exe":           true,
	"plink":             true,
	"plink.exe":         true,
	"tortoiseplink":     true,
	"tortoiseplink.exe": true,
	"gh":                true,
	"gh.exe":            true,
}

// FormatSSHCommandDisplay returns a safe, redacted display label for a Git
// core.sshCommand or GIT_SSH_COMMAND value so command flags, paths, env
// assignments, or unrecognized executables are never echoed verbatim.
func FormatSSHCommandDisplay(raw string) string {
	return formatSSHCommandDisplayFor(isWindowsPlatform, raw)
}

// SanitizeSSHCommandDisplay is an alias for FormatSSHCommandDisplay.
func SanitizeSSHCommandDisplay(raw string) string {
	return FormatSSHCommandDisplay(raw)
}

func formatSSHCommandDisplayFor(isWindows bool, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "(empty)"
	}
	if isGHGitSSHValue(isWindows, trimmed) {
		return "gh auth git-ssh"
	}
	if strings.ContainsAny(trimmed, sshDisallowedShellChars) {
		return "<shell command>"
	}
	parseTarget := trimmed
	if isWindows {
		parseTarget = normalizeWindowsSSHCommandEscapes(parseTarget)
	}
	tokens, err := shlex.Split(parseTarget)
	if err != nil || len(tokens) == 0 || tokens[0] == "" {
		return "<configured command>"
	}
	if strings.Contains(tokens[0], "=") || strings.HasPrefix(tokens[0], "-") {
		return "<configured command>"
	}
	exe := tokens[0]
	if isWindows {
		exe = strings.ReplaceAll(exe, `\`, "/")
	}
	base := path.Base(exe)
	if !recognizedSSHExecutables[strings.ToLower(base)] {
		return "<configured command>"
	}
	if len(tokens) > 1 {
		return base + " ..."
	}
	return base
}

// InspectSSHConfig checks effective Git configuration and environment variables
// for conflicts that would block or break scoped SSH routing via
// `credentials/ssh.gitconfig` (`core.sshCommand` and `ssh.variant`).
func InspectSSHConfig(ctx context.Context, store *Store, gitClient *git.Client, opts InspectSSHOptions) (SSHConfigReport, error) {
	if gitClient == nil {
		gitClient = &git.Client{}
	}
	if err := CheckGitVersion(ctx, gitClient); err != nil {
		return SSHConfigReport{}, err
	}
	envLookup := opts.EnvLookup
	if envLookup == nil {
		envLookup = os.LookupEnv
	}

	var report SSHConfigReport
	seen := map[string]bool{}
	addBlocking := func(issue SSHConfigIssue) {
		k := issue.Scope + "\x00" + issue.Origin + "\x00" + issue.Key + "\x00" + issue.Reason
		if !seen[k] {
			seen[k] = true
			report.Blocking = append(report.Blocking, issue)
		}
	}

	// Check environment overrides once regardless of directory count.
	for _, issue := range classifySSHEnvIssues(isWindowsPlatform, envLookup) {
		addBlocking(issue)
	}

	if opts.GlobalOnly {
		entries, err := listEffectiveGitConfigGlobalOnly(ctx, gitClient)
		if err != nil {
			return SSHConfigReport{}, err
		}
		for _, issue := range classifySSHConfigEntries(isWindowsPlatform, store, entries) {
			addBlocking(issue)
		}
		return report, nil
	}

	dirs := opts.ScopeDirs
	if len(dirs) == 0 {
		dirs = []string{""}
	}
	seenDirs := map[string]bool{}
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
			return SSHConfigReport{}, err
		}
		for _, issue := range classifySSHConfigEntries(isWindowsPlatform, store, entries) {
			addBlocking(issue)
		}
	}

	return report, nil
}

func classifySSHEnvIssues(isWindows bool, envLookup func(string) (string, bool)) []SSHConfigIssue {
	var issues []SSHConfigIssue
	if variant, ok := envLookup("GIT_SSH_VARIANT"); ok && strings.TrimSpace(variant) != "" && !IsSupportedSSHVariant(variant) {
		issues = append(issues, SSHConfigIssue{
			Scope:  "env",
			Origin: "environment",
			Key:    "GIT_SSH_VARIANT",
			Value:  strings.TrimSpace(variant),
			Reason: "unsupported ssh.variant; scoped SSH routing requires OpenSSH-compatible `ssh` or `auto`",
		})
	}
	if sshCmd, ok := envLookup("GIT_SSH_COMMAND"); ok && strings.TrimSpace(sshCmd) != "" {
		if !isGHGitSSHValue(isWindows, sshCmd) {
			issues = append(issues, SSHConfigIssue{
				Scope:  "env",
				Origin: "environment",
				Key:    "GIT_SSH_COMMAND",
				Value:  formatSSHCommandDisplayFor(isWindows, sshCmd),
				Reason: "GIT_SSH_COMMAND overrides Git core.sshCommand and bypasses scoped SSH routing",
			})
		}
	}
	return issues
}

func classifySSHConfigEntries(isWindows bool, store *Store, entries []gitConfigListEntry) []SSHConfigIssue {
	var (
		issues                    []SSHConfigIssue
		sawManagedAuth            bool
		lastPreManagedSSHCmd      *gitConfigListEntry
		lastPostManagedSSHCmd     *gitConfigListEntry
		lastHighSSHCmd            *gitConfigListEntry
		lastNonManagedSSHVariant  *gitConfigListEntry
		lastHighSSHVariant        *gitConfigListEntry
		lastPostManagedSSHVariant *gitConfigListEntry
	)

	for _, e := range entries {
		if store != nil && (store.IsManagedOrigin(e.origin) || isAuthIncludeEntry(store, e)) {
			sawManagedAuth = true
			continue
		}
		lowerKey := strings.ToLower(e.key)
		switch lowerKey {
		case "core.sshcommand":
			ev := e
			switch {
			case isHighPrecedenceScope(e.scope):
				lastHighSSHCmd = &ev
			case sawManagedAuth:
				lastPostManagedSSHCmd = &ev
			default:
				lastPreManagedSSHCmd = &ev
			}
		case "ssh.variant":
			ev := e
			lastNonManagedSSHVariant = &ev
			if isHighPrecedenceScope(e.scope) {
				lastHighSSHVariant = &ev
			} else if sawManagedAuth {
				lastPostManagedSSHVariant = &ev
			}
		}
	}

	if lastHighSSHCmd != nil {
		issues = append(issues, SSHConfigIssue{
			Scope:  lastHighSSHCmd.scope,
			Origin: lastHighSSHCmd.origin,
			Key:    "core.sshCommand",
			Value:  formatSSHCommandDisplayFor(isWindows, lastHighSSHCmd.value),
			Reason: "outranks global conditional includes and overrides `gh auth git-ssh`",
		})
	}
	if lastPostManagedSSHCmd != nil {
		issues = append(issues, SSHConfigIssue{
			Scope:  lastPostManagedSSHCmd.scope,
			Origin: lastPostManagedSSHCmd.origin,
			Key:    "core.sshCommand",
			Value:  formatSSHCommandDisplayFor(isWindows, lastPostManagedSSHCmd.value),
			Reason: "appears after `auth.gitconfig` include and overrides `gh auth git-ssh`",
		})
	}
	if lastPreManagedSSHCmd != nil && strings.TrimSpace(lastPreManagedSSHCmd.value) != "" {
		if _, err := parseUnderlyingSSHCommandFor(isWindows, lastPreManagedSSHCmd.value); err != nil {
			issues = append(issues, SSHConfigIssue{
				Scope:  lastPreManagedSSHCmd.scope,
				Origin: lastPreManagedSSHCmd.origin,
				Key:    "core.sshCommand",
				Value:  formatSSHCommandDisplayFor(isWindows, lastPreManagedSSHCmd.value),
				Reason: err.Error(),
			})
		}
	}

	// Report unsupported ssh.variant from the highest-precedence non-managed source.
	variantCheck := lastHighSSHVariant
	if variantCheck == nil {
		variantCheck = lastPostManagedSSHVariant
	}
	if variantCheck == nil {
		variantCheck = lastNonManagedSSHVariant
	}
	if variantCheck != nil && !IsSupportedSSHVariant(variantCheck.value) {
		issues = append(issues, SSHConfigIssue{
			Scope:  variantCheck.scope,
			Origin: variantCheck.origin,
			Key:    "ssh.variant",
			Value:  strings.TrimSpace(variantCheck.value),
			Reason: "unsupported ssh.variant; scoped SSH routing requires OpenSSH-compatible `ssh` or `auto`",
		})
	}

	return issues
}
