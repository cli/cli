package identity

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/cli/cli/v2/internal/ghinstance"
)

// ScopeKind identifies whether a persistent binding targets a directory tree or
// a repository family (main checkout and all linked worktrees).
type ScopeKind string

const (
	// ScopeOwner binds an identity to HTTPS repositories belonging to a GitHub
	// owner/organization on a specific host (using Git 2.36+ hasconfig:).
	ScopeOwner ScopeKind = "owner"
	// ScopeDirectory binds an identity to all non-bare, non-submodule
	// repositories under a directory tree (and cwd outside a repository).
	ScopeDirectory ScopeKind = "directory"
	// ScopeRepository binds an identity to a single repository's common Git
	// directory and all of its linked worktrees.
	ScopeRepository ScopeKind = "repository"
)

// Identity represents a reusable GitHub account identity backed by
// identities/<name>.gitconfig under the `gh` configuration directory.
// Name, Host, and Account are immutable after creation; optional Git commit
// attribution fields (GitName, GitEmail) and optional SSH host alias (SSHHost)
// can be updated in place.
type Identity struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Account  string `json:"account"`
	GitName  string `json:"gitName,omitempty"`
	GitEmail string `json:"gitEmail,omitempty"`
	SSHHost  string `json:"sshHost,omitempty"`
}

// Binding associates a saved Identity with either a directory tree or a
// repository's common Git directory for a specific GitHub host.
type Binding struct {
	Identity string    `json:"identity"`
	Host     string    `json:"host"`
	Kind     ScopeKind `json:"kind"`
	Path     string    `json:"path"`
}

var (
	// ErrIdentityExists is returned when creating an identity whose name
	// already exists (compared case-insensitively to prevent collisions on
	// case-insensitive filesystems).
	ErrIdentityExists = errors.New("identity already exists")
	// ErrIdentityNotFound is returned when a named identity does not exist.
	ErrIdentityNotFound = errors.New("identity not found")
	// ErrIdentityChanged is returned when an identity or its bindings were
	// modified concurrently before a conditional delete.
	ErrIdentityChanged = errors.New("identity changed before deletion")
	// ErrBindingNotFound is returned when unbinding a scope that has no binding.
	ErrBindingNotFound = errors.New("binding not found")
	// ErrNotGitRepository is returned when a repository scope is required
	// outside a Git repository.
	ErrNotGitRepository = errors.New("not a Git repository")
	// ErrBareRepository is returned when attempting to bind a bare repository.
	ErrBareRepository = errors.New("bare repositories are not supported")
	// ErrSubmodule is returned when attempting to bind a Git submodule.
	ErrSubmodule = errors.New("Git submodules are not supported")
	// ErrDirectoryInsideRepo is returned when attempting to create a directory
	// binding inside an existing Git working tree.
	ErrDirectoryInsideRepo = errors.New("directory is inside an existing Git repository")
	// ErrUnsupportedGitVersion is returned when the installed Git version is
	// older than the minimum required for scope-aware config inspection.
	ErrUnsupportedGitVersion = errors.New("Git 2.26 or newer is required")
	// ErrUnsupportedGitVersionForOwner is returned when the installed Git
	// version is older than 2.36, which is required for owner bindings
	// (`hasconfig:remote.*.url:`).
	ErrUnsupportedGitVersionForOwner = errors.New("Git 2.36 or newer is required for owner bindings")
)

const (
	maxIdentityNameLen   = 128
	maxGitAttributionLen = 512
	maxOwnerLen          = 64
	maxSSHHostLen        = 255
)

// windowsReservedNames cannot be used as file stems on Windows regardless of
// extension (for example "CON.gitconfig").
var windowsReservedNames = []string{
	"CON", "PRN", "AUX", "NUL",
	"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
	"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
}

// ValidateName verifies that name is safe for both Git config subsection names
// and cross-platform filenames under identities/<name>.gitconfig.
func ValidateName(name string) error {
	if name == "" {
		return errors.New("identity name cannot be empty")
	}
	if len(name) > maxIdentityNameLen {
		return fmt.Errorf("identity name must be at most %d characters", maxIdentityNameLen)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isAllowedPunct := c == '.' || c == '_' || c == '-'
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("identity name %q must start with an ASCII letter or digit", name)
		}
		if !isAlphaNum && !isAllowedPunct {
			return fmt.Errorf("identity name %q may contain only ASCII letters, digits, '.', '_', and '-'", name)
		}
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("identity name %q cannot contain '..'", name)
	}
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	if slices.Contains(windowsReservedNames, strings.ToUpper(stem)) {
		return fmt.Errorf("identity name %q is reserved on Windows", name)
	}
	return nil
}

// NormalizeHost validates and lowercases a GitHub hostname while preserving
// exact host keys (such as garage.github.com).
func NormalizeHost(host string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", errors.New("hostname cannot be empty")
	}
	if strings.ContainsAny(trimmed, "/\\:*?[] \t\r\n\x00") {
		return "", fmt.Errorf("invalid hostname %q", host)
	}
	if strings.HasPrefix(trimmed, ".") || strings.HasSuffix(trimmed, ".") || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("invalid hostname %q", host)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
	}
	return strings.ToLower(trimmed), nil
}

// ValidateAccount checks that account is a non-empty GitHub login safe for
// Git config values.
func ValidateAccount(account string) error {
	if account == "" {
		return errors.New("account login cannot be empty")
	}
	if strings.TrimSpace(account) != account {
		return fmt.Errorf("account login %q cannot have leading or trailing whitespace", account)
	}
	for i := 0; i < len(account); i++ {
		c := account[i]
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("account login %q contains invalid characters", account)
		}
	}
	return nil
}

// NormalizeGitName validates and trims an optional Git user.name value.
// Values must be valid UTF-8, contain no ASCII control characters (0x00-0x1f
// or 0x7f, including tabs and newlines), and be non-empty after trimming.
func NormalizeGitName(value string) (string, error) {
	return normalizeGitAttributionValue("git name", value)
}

// NormalizeGitEmail validates and trims an optional Git user.email value.
// Values must be valid UTF-8, contain no ASCII control characters (0x00-0x1f
// or 0x7f, including tabs and newlines), and be non-empty after trimming.
func NormalizeGitEmail(value string) (string, error) {
	return normalizeGitAttributionValue("git email", value)
}

func normalizeGitAttributionValue(label, value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("%s must be valid UTF-8", label)
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("%s cannot contain control characters", label)
		}
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%s cannot be empty", label)
	}
	if len(trimmed) > maxGitAttributionLen {
		return "", fmt.Errorf("%s must be at most %d bytes", label, maxGitAttributionLen)
	}
	return trimmed, nil
}

// NormalizeOwner validates and lowercases a GitHub repository owner or
// organization login (`[A-Za-z0-9](?:[A-Za-z0-9_-]*[A-Za-z0-9])?`, max 64 chars,
// including Enterprise Managed User logins with underscores) with no globs,
// whitespace, or control characters.
func NormalizeOwner(owner string) (string, error) {
	if owner == "" {
		return "", errors.New("owner cannot be empty")
	}
	if len(owner) > maxOwnerLen {
		return "", fmt.Errorf("owner %q must be at most %d characters", owner, maxOwnerLen)
	}
	isASCIIAlphaNum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	if !isASCIIAlphaNum(owner[0]) || !isASCIIAlphaNum(owner[len(owner)-1]) {
		return "", fmt.Errorf("invalid owner %q: must start and end with an ASCII letter or digit", owner)
	}
	for i := 0; i < len(owner); i++ {
		c := owner[i]
		if !isASCIIAlphaNum(c) && c != '-' && c != '_' {
			return "", fmt.Errorf("invalid owner %q: may contain only ASCII letters, digits, '-', and '_'", owner)
		}
	}
	return strings.ToLower(owner), nil
}

// ValidateSSHHost verifies that alias is a safe SSH host alias or hostname
// (`^[A-Za-z0-9][A-Za-z0-9._-]*$`, max 255 bytes) with no leading hyphen,
// whitespace, path separators, control characters, or shell metacharacters.
func ValidateSSHHost(alias string) error {
	if alias == "" {
		return errors.New("SSH host alias cannot be empty")
	}
	if len(alias) > maxSSHHostLen {
		return fmt.Errorf("SSH host alias must be at most %d characters", maxSSHHostLen)
	}
	isASCIIAlphaNum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	if !isASCIIAlphaNum(alias[0]) {
		return fmt.Errorf("invalid SSH host alias %q: must start with an ASCII letter or digit", alias)
	}
	for i := 0; i < len(alias); i++ {
		c := alias[i]
		if !isASCIIAlphaNum(c) && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("invalid SSH host alias %q: may contain only ASCII letters, digits, '.', '_', and '-'", alias)
		}
	}
	return nil
}

// GistCredentialHost returns the separate gist hostname for host (such as
// "gist.github.com" for "github.com" or "gist.tenant.ghe.com" for
// "tenant.ghe.com") when ghinstance.GistHost(host) uses a distinct "gist."
// subdomain. Hosts whose gists live under "<host>/gist/" return ("", false).
func GistCredentialHost(host string) (string, bool) {
	gistHost := strings.TrimSuffix(ghinstance.GistHost(host), "/")
	if !strings.HasPrefix(strings.ToLower(gistHost), "gist.") {
		return "", false
	}
	return strings.ToLower(gistHost), true
}
