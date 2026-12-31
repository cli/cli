package identity

import "strings"

// These legacy shell helpers remain local to SSH. Credential helpers use git's
// shared command formatter and recognizer instead.
func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func hasUnquotedShellMeta(s string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
				continue
			}
			if c == '`' || c == '$' {
				return true
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '#', ';', '&', '|', '`', '$', '<', '>', '(', ')', '\n', '\r':
			return true
		}
	}
	return false
}
