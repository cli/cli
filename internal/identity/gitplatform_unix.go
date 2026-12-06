//go:build !windows

package identity

import (
	"errors"
	"os"
)

const isWindowsPlatform = false

// CanonicalizeFSPath resolves symlinks physically (and exact on-disk casing on
// macOS) without rejecting valid filesystem characters such as brackets.
func CanonicalizeFSPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path cannot be empty")
	}
	resolved, err := resolveSymlinksPhysical(p)
	if err != nil {
		return "", err
	}
	return normalizeUnixPath(resolved), nil
}

func renameAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}

func formatGitSSHCommandForOS(ghPath string) string {
	return posixSingleQuote(ghPath) + " auth git-ssh"
}
