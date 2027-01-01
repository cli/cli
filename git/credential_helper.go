package git

import (
	"path/filepath"
	"strings"

	"github.com/google/shlex"
)

// CredentialHelperCommand formats the plain GitHub CLI credential helper for
// Git's shell, preserving executable paths containing spaces or apostrophes.
func CredentialHelperCommand(executable string) string {
	return "!'" + strings.ReplaceAll(filepath.ToSlash(executable), "'", `'\''`) + "' auth git-credential"
}

// IsCredentialHelper reports whether value invokes only `gh auth git-credential`,
// without extra arguments, shell expansion, comments or command chaining.
func IsCredentialHelper(value string) bool {
	command := strings.TrimSpace(value)
	if strings.HasPrefix(command, "!") {
		command = command[1:]
	} else if !filepath.IsAbs(command) && !strings.HasPrefix(command, "/") {
		// Git for Windows also runs MSYS paths such as /c/Users/... directly.
		return false
	}
	if hasHelperShellMeta(command) {
		return false
	}
	args, err := shlex.Split(normalizeHelperCommand(command))
	return err == nil && len(args) == 3 && isHelperExecutable(args[0]) &&
		args[1] == "auth" && args[2] == "git-credential"
}

func hasHelperShellMeta(command string) bool {
	var quote byte
	for i := 0; i < len(command); i++ {
		c := command[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if c == '\\' {
			i++
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
			} else if c == '`' || c == '$' {
				return true
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '#', ';', '&', '|', '`', '$', '<', '>', '(', ')', '\n', '\r':
			return true
		}
	}
	return false
}
