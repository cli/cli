//go:build !windows

package git

import "path/filepath"

func normalizeHelperCommand(command string) string {
	return command
}

func isHelperExecutable(executable string) bool {
	return filepath.Base(executable) == "gh"
}
