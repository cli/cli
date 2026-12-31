package ghcmd

import (
	"path/filepath"
	"strings"
)

func normalizeExecutablePath(executable string) string {
	volume := filepath.VolumeName(executable)
	if volume == "" && (strings.HasPrefix(executable, `\\`) || strings.HasPrefix(executable, "//") ||
		strings.HasPrefix(executable, `\??\`)) {
		return executable
	}
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return executable
	}
	return absolute
}
