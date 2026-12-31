package git

import (
	"path/filepath"
	"strings"
)

func normalizeHelperCommand(command string) string {
	var b strings.Builder
	for i := 0; i < len(command); i++ {
		if command[i] == '\\' && (i+1 == len(command) || (command[i+1] != '\'' && command[i+1] != '"')) {
			b.WriteByte('/')
		} else {
			b.WriteByte(command[i])
		}
	}
	return b.String()
}

func isHelperExecutable(executable string) bool {
	base := filepath.Base(executable)
	return strings.EqualFold(base, "gh") || strings.EqualFold(base, "gh.exe")
}
