package identity

import (
	"bufio"
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// escapeGitConfigValue escapes a value for a double-quoted Git config string.
func escapeGitConfigValue(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// escapeGitConfigSubsection escapes a subsection name inside [section "..."]
// per git-config(1), where only backslash and double-quote are escaped.
func escapeGitConfigSubsection(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// renderIdentityConfig renders identities/<name>.gitconfig for id.
// Optional [user] attribution lines are emitted only when GitName or GitEmail
// is non-empty so unbound or non-attributed identities leave Git user.name and
// user.email untouched.
func renderIdentityConfig(id Identity) []byte {
	var b strings.Builder
	b.WriteString("# Managed by `gh auth identity`. Manual changes may be overwritten.\n")
	fmt.Fprintf(&b, "[gh-identity %s]\n", escapeGitConfigSubsection(id.Host))
	fmt.Fprintf(&b, "\tname = %s\n", escapeGitConfigValue(id.Name))
	fmt.Fprintf(&b, "\taccount = %s\n", escapeGitConfigValue(id.Account))
	if id.GitName != "" {
		fmt.Fprintf(&b, "\tgitName = %s\n", escapeGitConfigValue(id.GitName))
	}
	if id.GitEmail != "" {
		fmt.Fprintf(&b, "\tgitEmail = %s\n", escapeGitConfigValue(id.GitEmail))
	}
	fmt.Fprintf(&b, "[credential %s]\n", escapeGitConfigSubsection("https://"+id.Host))
	fmt.Fprintf(&b, "\tusername = %s\n", escapeGitConfigValue(id.Account))
	if gistHost, ok := GistCredentialHost(id.Host); ok {
		fmt.Fprintf(&b, "[credential %s]\n", escapeGitConfigSubsection("https://"+gistHost))
		fmt.Fprintf(&b, "\tusername = %s\n", escapeGitConfigValue(id.Account))
	}
	if id.GitName != "" || id.GitEmail != "" {
		b.WriteString("[user]\n")
		if id.GitName != "" {
			fmt.Fprintf(&b, "\tname = %s\n", escapeGitConfigValue(id.GitName))
		}
		if id.GitEmail != "" {
			fmt.Fprintf(&b, "\temail = %s\n", escapeGitConfigValue(id.GitEmail))
		}
	}
	return []byte(b.String())
}

// renderCredentialConfig renders credentials/<host>.gitconfig for host using
// plain `gh auth git-credential` (no --identity flag).
func renderCredentialConfig(isWindows bool, host, ghPath string) []byte {
	helperCmd := formatGitHelperCommand(isWindows, ghPath)
	var b strings.Builder
	b.WriteString("# Managed by `gh auth use`. Do not edit.\n")
	fmt.Fprintf(&b, "[credential %s]\n", escapeGitConfigSubsection("https://"+host))
	b.WriteString("\thelper =\n")
	fmt.Fprintf(&b, "\thelper = %s\n", escapeGitConfigValue(helperCmd))
	if gistHost, ok := GistCredentialHost(host); ok {
		fmt.Fprintf(&b, "[credential %s]\n", escapeGitConfigSubsection("https://"+gistHost))
		b.WriteString("\thelper =\n")
		fmt.Fprintf(&b, "\thelper = %s\n", escapeGitConfigValue(helperCmd))
	}
	return []byte(b.String())
}

// sortBindings orders bindings in ascending Git precedence: directory bindings
// from shallowest to deepest, followed by repository bindings. Within the same
// tier, bindings are sorted deterministically by path, host, and identity name.
func sortBindings(isWindows bool, bindings []Binding) []Binding {
	out := slices.Clone(bindings)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Kind != b.Kind {
			return a.Kind == ScopeDirectory
		}
		if a.Kind == ScopeDirectory {
			da, db := pathDepth(isWindows, a.Path), pathDepth(isWindows, b.Path)
			if da != db {
				return da < db
			}
		}
		pa, pb := normalizeGitPath(isWindows, a.Path), normalizeGitPath(isWindows, b.Path)
		if isWindows {
			la, lb := strings.ToLower(pa), strings.ToLower(pb)
			if la != lb {
				return la < lb
			}
		} else if pa != pb {
			return pa < pb
		}
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return a.Identity < b.Identity
	})
	return out
}

// renderAuthConfig renders auth.gitconfig containing [gh-auth-binding "<idx>"]
// metadata and scoped [includeIf ...] directives only (never unscoped
// [credential ...] blocks), ordered shallowest directory -> deepest directory
// -> repository so Git's last-writer-wins rules match gh's precedence.
func renderAuthConfig(isWindows bool, bindings []Binding, credPathFunc func(host string) string, identityPathFunc func(name string) string) []byte {
	sorted := sortBindings(isWindows, bindings)
	var b strings.Builder
	b.WriteString("# Managed by `gh auth use`. Do not edit.\n")
	for idx, bind := range sorted {
		fmt.Fprintf(&b, "[gh-auth-binding %q]\n", strconv.Itoa(idx))
		fmt.Fprintf(&b, "\tidentity = %s\n", escapeGitConfigValue(bind.Identity))
		fmt.Fprintf(&b, "\thost = %s\n", escapeGitConfigValue(bind.Host))
		if bind.Kind == ScopeDirectory {
			fmt.Fprintf(&b, "\tdirectory = %s\n", escapeGitConfigValue(bind.Path))
		} else {
			fmt.Fprintf(&b, "\trepository = %s\n", escapeGitConfigValue(bind.Path))
		}

		credPath := normalizeGitPath(isWindows, credPathFunc(bind.Host))
		idPath := normalizeGitPath(isWindows, identityPathFunc(bind.Identity))
		var directives []string
		if bind.Kind == ScopeDirectory {
			directives = directoryIncludePatterns(isWindows, bind.Path)
		} else {
			directives = repositoryIncludePatterns(isWindows, bind.Path)
		}
		for _, dir := range directives {
			fmt.Fprintf(&b, "[includeIf %s]\n", escapeGitConfigSubsection(dir))
			fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(credPath))
			fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(idPath))
		}
	}
	return []byte(b.String())
}

type gitConfigSection struct {
	name       string
	subsection string
	values     map[string][]string
}

// parseGitConfig parses a subset of Git INI config syntax sufficient for
// gh-managed identity and auth.gitconfig files without spawning a git process.
func parseGitConfig(data []byte) ([]gitConfigSection, error) {
	var sections []gitConfigSection
	var current *gitConfigSection

	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			secName, sub, err := parseSectionHeader(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNum, err)
			}
			sections = append(sections, gitConfigSection{
				name:       strings.ToLower(secName),
				subsection: sub,
				values:     map[string][]string{},
			})
			current = &sections[len(sections)-1]
			continue
		}
		if current == nil {
			return nil, fmt.Errorf("line %d: key outside section", lineNum)
		}
		before, after, ok := strings.Cut(line, "=")
		if !ok {
			key := strings.ToLower(strings.TrimSpace(line))
			current.values[key] = append(current.values[key], "true")
			continue
		}
		key := strings.ToLower(strings.TrimSpace(before))
		val, err := parseGitConfigValue(strings.TrimSpace(after))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNum, err)
		}
		current.values[key] = append(current.values[key], val)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return sections, nil
}

func parseSectionHeader(line string) (string, string, error) {
	inQuote := false
	escaped := false
	end := -1
	for i := 1; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuote && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && c == ']' {
			end = i
			break
		}
	}
	if end < 0 {
		return "", "", fmt.Errorf("unterminated section header %q", line)
	}
	inner := strings.TrimSpace(line[1:end])
	if inner == "" {
		return "", "", fmt.Errorf("empty section header %q", line)
	}
	quoteIdx := strings.IndexByte(inner, '"')
	if quoteIdx < 0 {
		return inner, "", nil
	}
	secName := strings.TrimSpace(inner[:quoteIdx])
	subRaw := strings.TrimSpace(inner[quoteIdx:])
	sub, err := parseGitConfigSubsection(subRaw)
	if err != nil {
		return "", "", err
	}
	return secName, sub, nil
}

// parseGitConfigSubsection unescapes a quoted subsection name per git-config(1),
// where backslash escapes only the immediately following character (such as \\
// and \") rather than interpreting \t or \n.
func parseGitConfigSubsection(raw string) (string, error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", fmt.Errorf("invalid subsection header %q", raw)
	}
	var b strings.Builder
	for i := 1; i < len(raw)-1; i++ {
		c := raw[i]
		if c == '\\' {
			if i+1 >= len(raw)-1 {
				return "", fmt.Errorf("dangling escape in subsection %q", raw)
			}
			i++
			b.WriteByte(raw[i])
			continue
		}
		if c == '"' {
			return "", fmt.Errorf("unescaped quote in subsection %q", raw)
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func parseGitConfigValue(raw string) (string, error) {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inQuote {
			if c == '#' || c == ';' {
				break
			}
			if c == '"' {
				inQuote = true
				continue
			}
			if c == '\\' && i+1 < len(raw) {
				i++
				b.WriteByte(unescapeGitChar(raw[i]))
				continue
			}
			b.WriteByte(c)
			continue
		}
		if c == '"' {
			inQuote = false
			continue
		}
		if c == '\\' {
			if i+1 >= len(raw) {
				return "", fmt.Errorf("dangling escape in %q", raw)
			}
			i++
			b.WriteByte(unescapeGitChar(raw[i]))
			continue
		}
		b.WriteByte(c)
	}
	if inQuote {
		return "", fmt.Errorf("unterminated quote in %q", raw)
	}
	if !strings.HasPrefix(raw, `"`) {
		return strings.TrimRight(b.String(), " \t"), nil
	}
	return b.String(), nil
}

func unescapeGitChar(c byte) byte {
	switch c {
	case 'n':
		return '\n'
	case 't':
		return '\t'
	case 'b':
		return '\b'
	default:
		return c
	}
}

func lastValue(m map[string][]string, key string) string {
	vals := m[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

// parseIdentityConfig parses identities/<name>.gitconfig into an Identity.
func parseIdentityConfig(data []byte) (Identity, error) {
	sections, err := parseGitConfig(data)
	if err != nil {
		return Identity{}, err
	}
	for _, s := range sections {
		if s.name != "gh-identity" {
			continue
		}
		host, err := NormalizeHost(s.subsection)
		if err != nil {
			return Identity{}, err
		}
		name := lastValue(s.values, "name")
		account := lastValue(s.values, "account")
		if err := ValidateName(name); err != nil {
			return Identity{}, err
		}
		if err := ValidateAccount(account); err != nil {
			return Identity{}, err
		}
		var gitName, gitEmail string
		if raw := lastValue(s.values, "gitname"); raw != "" {
			gitName, err = NormalizeGitName(raw)
			if err != nil {
				return Identity{}, err
			}
		}
		if raw := lastValue(s.values, "gitemail"); raw != "" {
			gitEmail, err = NormalizeGitEmail(raw)
			if err != nil {
				return Identity{}, err
			}
		}
		return Identity{
			Name:     name,
			Host:     host,
			Account:  account,
			GitName:  gitName,
			GitEmail: gitEmail,
		}, nil
	}
	return Identity{}, fmt.Errorf("missing [gh-identity] section")
}

// parseAuthConfigBindings parses [gh-auth-binding "<idx>"] sections from
// auth.gitconfig.
func parseAuthConfigBindings(isWindows bool, data []byte) ([]Binding, error) {
	sections, err := parseGitConfig(data)
	if err != nil {
		return nil, err
	}
	var bindings []Binding
	for _, s := range sections {
		if s.name != "gh-auth-binding" {
			continue
		}
		idName := lastValue(s.values, "identity")
		host, err := NormalizeHost(lastValue(s.values, "host"))
		if err != nil {
			return nil, fmt.Errorf("binding %q: %w", s.subsection, err)
		}
		if err := ValidateName(idName); err != nil {
			return nil, fmt.Errorf("binding %q: %w", s.subsection, err)
		}
		dir := lastValue(s.values, "directory")
		repo := lastValue(s.values, "repository")
		switch {
		case dir != "" && repo != "":
			return nil, fmt.Errorf("binding %q sets both directory and repository", s.subsection)
		case dir != "":
			bindings = append(bindings, Binding{
				Identity: idName,
				Host:     host,
				Kind:     ScopeDirectory,
				Path:     normalizeGitPath(isWindows, dir),
			})
		case repo != "":
			bindings = append(bindings, Binding{
				Identity: idName,
				Host:     host,
				Kind:     ScopeRepository,
				Path:     normalizeGitPath(isWindows, repo),
			})
		default:
			return nil, fmt.Errorf("binding %q missing directory or repository", s.subsection)
		}
	}
	return sortBindings(isWindows, bindings), nil
}
