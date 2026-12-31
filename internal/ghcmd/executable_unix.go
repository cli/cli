//go:build !windows

package ghcmd

import (
	"os"
	"path/filepath"
	"strings"
)

func normalizeExecutablePath(executable string) string {
	dir, base := filepath.Split(executable)
	if base == "" || base == "." || base == ".." {
		return executable
	}
	if !filepath.IsAbs(executable) {
		wd, err := os.Getwd()
		if err != nil {
			return executable
		}
		executable = wd + "/" + executable
		dir, base = filepath.Split(executable)
	}
	parts := strings.Split(dir, "/")
	lastParent := -1
	for i, part := range parts {
		if part == ".." {
			lastParent = i
		}
	}
	if lastParent < 0 {
		return filepath.Clean(executable)
	}
	// Resolve only through the last ".."; later directory and binary symlinks
	// can be upgrade-stable Homebrew entry points.
	prefix, err := filepath.EvalSymlinks(strings.Join(parts[:lastParent+1], "/"))
	if err != nil {
		return executable
	}
	return filepath.Join(append([]string{prefix}, append(parts[lastParent+1:], base)...)...)
}
