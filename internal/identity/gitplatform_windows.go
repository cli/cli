//go:build windows

package identity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const gitDirCondition = "gitdir/i:"
const isWindowsPlatform = true

func normalizeGitPath(path string) string {
	cleaned := filepath.Clean(path)
	volume := filepath.VolumeName(cleaned)
	if len(volume) == 2 && volume[1] == ':' {
		cleaned = strings.ToUpper(volume[:1]) + cleaned[1:]
	}
	return filepath.ToSlash(cleaned)
}

func compareGitPaths(a, b string) int {
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

func validateScopePathPlatform(string) error {
	return nil
}

const (
	errSharingViolation syscall.Errno = 32
	errAccessDenied     syscall.Errno = 5
)

// CanonicalizeFSPath resolves symlinks and junctions physically and normalizes
// slashes and drive-letter casing.
func CanonicalizeFSPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path cannot be empty")
	}
	resolved, err := resolveSymlinksPhysical(p)
	if err != nil {
		return "", err
	}
	return normalizeGitPath(resolved), nil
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
