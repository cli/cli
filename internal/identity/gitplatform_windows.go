//go:build windows

package identity

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"time"
)

const isWindowsPlatform = true

const (
	errSharingViolation syscall.Errno = 32
	errAccessDenied     syscall.Errno = 5
)

// CanonicalizeFSPath resolves symlinks and junctions physically and normalizes
// slashes and drive-letter casing without rejecting valid filesystem characters.
func CanonicalizeFSPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path cannot be empty")
	}
	resolved, err := resolveSymlinksPhysical(p)
	if err != nil {
		return "", err
	}
	return normalizeWindowsPath(resolved), nil
}

// renameAtomic renames tmpPath over targetPath with bounded retries for
// transient Windows sharing violations (for example antivirus or indexer scans).
func renameAtomic(tmpPath, targetPath string) error {
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		err = os.Rename(tmpPath, targetPath)
		if err == nil {
			return nil
		}
		if !isTransientWindowsRenameErr(err) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return err
}

func isTransientWindowsRenameErr(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == errSharingViolation || errno == errAccessDenied
}

// formatGitSSHCommandForOS converts Windows backslashes to forward slashes
// before POSIX single-quoting because Git for Windows runs core.sshCommand
// and GIT_SSH_COMMAND through sh.exe.
func formatGitSSHCommandForOS(ghPath string) string {
	return posixSingleQuote(strings.ReplaceAll(ghPath, `\`, "/")) + " auth git-ssh"
}
