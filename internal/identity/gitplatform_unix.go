//go:build !windows

package identity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const gitDirCondition = "gitdir:"
const isWindowsPlatform = false

func normalizeGitPath(path string) string {
	return filepath.Clean(path)
}

func compareGitPaths(a, b string) int {
	return strings.Compare(a, b)
}

func validateScopePathPlatform(path string) error {
	if strings.ContainsRune(path, '\\') {
		return fmt.Errorf("scope path %q cannot contain backslashes", path)
	}
	return nil
}

// CanonicalizeFSPath resolves symlinks physically (and exact on-disk casing on
// macOS).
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

func renameAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}
