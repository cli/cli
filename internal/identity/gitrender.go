package identity

import (
	"bufio"
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	ghauth "github.com/cli/go-gh/v2/pkg/auth"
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
	if id.SSHHost != "" {
		fmt.Fprintf(&b, "\tsshHost = %s\n", escapeGitConfigValue(id.SSHHost))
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

// renderIdentityAttributionConfig renders identities/attribution/<name>.gitconfig
// containing ONLY [user] attribution lines (never [credential] username lines)
// so owner hasconfig:remote.*.url: includes never leak a host-wide credential
// username across unrelated remotes in multi-remote/fork repositories.
func renderIdentityAttributionConfig(id Identity) []byte {
	if id.GitName == "" && id.GitEmail == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# Managed by `gh auth identity`. Manual changes may be overwritten.\n")
	b.WriteString("[user]\n")
	if id.GitName != "" {
		fmt.Fprintf(&b, "\tname = %s\n", escapeGitConfigValue(id.GitName))
	}
	if id.GitEmail != "" {
		fmt.Fprintf(&b, "\temail = %s\n", escapeGitConfigValue(id.GitEmail))
	}
	return []byte(b.String())
}

// renderCredentialConfig renders credentials/<host>.gitconfig for host using
// plain `gh auth git-credential` (no --identity flag and no useHttpPath).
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

// renderOwnerCredentialConfig renders credentials/owners/<host>.gitconfig for
// owner-scoped bindings, clearing any pre-existing host/global credential
// username and enabling useHttpPath = true ONLY inside owner
// hasconfig:remote.*.url: includeIf blocks so repository and directory bindings
// are completely unaffected and multi-remote forks route per URL path without
// host-wide credential.<host>.username leakage.
func renderOwnerCredentialConfig(isWindows bool, host, ghPath string) []byte {
	helperCmd := formatGitHelperCommand(isWindows, ghPath)
	var b strings.Builder
	b.WriteString("# Managed by `gh auth use --owner`. Do not edit.\n")
	fmt.Fprintf(&b, "[credential %s]\n", escapeGitConfigSubsection("https://"+host))
	b.WriteString("\thelper =\n")
	fmt.Fprintf(&b, "\thelper = %s\n", escapeGitConfigValue(helperCmd))
	b.WriteString("\tusername =\n")
	b.WriteString("\tuseHttpPath = true\n")
	return []byte(b.String())
}

// renderSSHConfig renders credentials/ssh/config.gitconfig, which is written
// ONLY when at least one active binding references an identity with SSHHost != ""
// and included ONLY inside that binding's [includeIf ...] directives (never
// unscoped in auth.gitconfig).
func renderSSHConfig(isWindows bool, ghPath string) []byte {
	sshCmd := formatGitSSHCommand(isWindows, ghPath)
	var b strings.Builder
	b.WriteString("# Managed by `gh auth use`. Do not edit.\n")
	b.WriteString("[core]\n")
	fmt.Fprintf(&b, "\tsshCommand = %s\n", escapeGitConfigValue(sshCmd))
	b.WriteString("[ssh]\n")
	b.WriteString("\tvariant = \"ssh\"\n")
	return []byte(b.String())
}

// asciiCaseInsensitiveGlob turns ASCII letters in s into Git wildmatch
// case-insensitive character classes (for example "acme" -> "[aA][cC][mM][eE]")
// while keeping digits, dots, hyphens, and underscores literal.
func asciiCaseInsensitiveGlob(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			b.WriteByte('[')
			b.WriteByte(c)
			b.WriteByte(c - 'a' + 'A')
			b.WriteByte(']')
			continue
		}
		if c >= 'A' && c <= 'Z' {
			lower := c - 'A' + 'a'
			b.WriteByte('[')
			b.WriteByte(lower)
			b.WriteByte(c)
			b.WriteByte(']')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// ownerIncludePatterns returns the Git 2.36+ hasconfig:remote.*.url: includeIf
// conditions matching HTTPS remotes (case-insensitive host and owner, with or
// without embedded userinfo, and with or without explicit :443 port).
func ownerIncludePatterns(host, owner string) []string {
	hostGlob := asciiCaseInsensitiveGlob(host)
	ownerGlob := asciiCaseInsensitiveGlob(owner)
	return []string{
		fmt.Sprintf("hasconfig:remote.*.url:https://%s/%s/**", hostGlob, ownerGlob),
		fmt.Sprintf("hasconfig:remote.*.url:https://*@%s/%s/**", hostGlob, ownerGlob),
		fmt.Sprintf("hasconfig:remote.*.url:https://%s:443/%s/**", hostGlob, ownerGlob),
		fmt.Sprintf("hasconfig:remote.*.url:https://*@%s:443/%s/**", hostGlob, ownerGlob),
	}
}

// ownerSSHIncludePatterns returns Git 2.36+ hasconfig:remote.*.url: includeIf
// conditions matching SSH remotes (SCP-style with or without userinfo/leading
// slash, ssh:// and git+ssh:// with optional userinfo and default port :22,
// plus ssh.<host> SCP, port-less, :22, and :443 variants for github.com and
// *.ghe.com tenancies) for an SSH-enabled owner binding (SSHHost != "").
func ownerSSHIncludePatterns(host, owner, sshHost string) []string {
	ownerGlob := asciiCaseInsensitiveGlob(owner)
	hosts := []string{host}
	if sshHost != "" && !strings.EqualFold(sshHost, host) {
		hosts = append(hosts, sshHost)
	}
	hasSSH443Host := strings.EqualFold(host, "github.com") || ghauth.IsTenancy(host)
	if hasSSH443Host {
		sshHost443 := "ssh." + host
		if !slices.ContainsFunc(hosts, func(h string) bool { return strings.EqualFold(h, sshHost443) }) {
			hosts = append(hosts, sshHost443)
		}
	}
	var out []string
	for _, h := range hosts {
		hGlob := asciiCaseInsensitiveGlob(h)
		out = append(out,
			fmt.Sprintf("hasconfig:remote.*.url:*@%s:%s/**", hGlob, ownerGlob),
			fmt.Sprintf("hasconfig:remote.*.url:*@%s:/%s/**", hGlob, ownerGlob),
			fmt.Sprintf("hasconfig:remote.*.url:%s:%s/**", hGlob, ownerGlob),
			fmt.Sprintf("hasconfig:remote.*.url:%s:/%s/**", hGlob, ownerGlob),
		)
		for _, scheme := range []string{"ssh", "git+ssh"} {
			out = append(out,
				fmt.Sprintf("hasconfig:remote.*.url:%s://*@%s/%s/**", scheme, hGlob, ownerGlob),
				fmt.Sprintf("hasconfig:remote.*.url:%s://%s/%s/**", scheme, hGlob, ownerGlob),
				fmt.Sprintf("hasconfig:remote.*.url:%s://*@%s:22/%s/**", scheme, hGlob, ownerGlob),
				fmt.Sprintf("hasconfig:remote.*.url:%s://%s:22/%s/**", scheme, hGlob, ownerGlob),
			)
		}
	}
	if hasSSH443Host {
		ssh443Glob := asciiCaseInsensitiveGlob("ssh." + host)
		for _, scheme := range []string{"ssh", "git+ssh"} {
			out = append(out,
				fmt.Sprintf("hasconfig:remote.*.url:%s://*@%s:443/%s/**", scheme, ssh443Glob, ownerGlob),
				fmt.Sprintf("hasconfig:remote.*.url:%s://%s:443/%s/**", scheme, ssh443Glob, ownerGlob),
			)
		}
	}
	return out
}

func scopeKindRank(k ScopeKind) int {
	switch k {
	case ScopeOwner:
		return 0
	case ScopeDirectory:
		return 1
	case ScopeRepository:
		return 2
	default:
		return 3
	}
}

// sortBindings orders bindings in ascending Git precedence: owner bindings,
// then directory bindings from shallowest to deepest, followed by repository
// bindings. Within the same tier, bindings are sorted deterministically by
// path/owner, host, and identity name.
func sortBindings(isWindows bool, bindings []Binding) []Binding {
	out := slices.Clone(bindings)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Kind != b.Kind {
			return scopeKindRank(a.Kind) < scopeKindRank(b.Kind)
		}
		if a.Kind == ScopeOwner {
			if a.Host != b.Host {
				return a.Host < b.Host
			}
			la, lb := strings.ToLower(a.Path), strings.ToLower(b.Path)
			if la != lb {
				return la < lb
			}
			return a.Identity < b.Identity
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
// [credential ...] or [core] sshCommand blocks), ordered owner -> shallowest
// directory -> deepest directory -> repository so Git's last-writer-wins rules
// match `gh`'s precedence. Owner bindings include credentials/owners/<host>.gitconfig
// and attribution-only identities/attribution/<name>.gitconfig (never the full
// identity file with host-wide credential.<host>.username). Scoped SSH config
// (credentials/ssh.gitconfig) is included ONLY inside [includeIf ...] blocks
// whose identity sets SSHHost != "".
func renderAuthConfig(
	isWindows bool,
	bindings []Binding,
	credPathFunc func(host string) string,
	ownerCredPathFunc func(host string) string,
	identityPathFunc func(name string) string,
	ownerAttrPathFunc func(name string) string,
	sshConfigPath string,
	identityLookup func(name string) (Identity, bool),
) []byte {
	sorted := sortBindings(isWindows, bindings)
	normSSHPath := ""
	if sshConfigPath != "" {
		normSSHPath = normalizeGitPath(isWindows, sshConfigPath)
	}
	var b strings.Builder
	b.WriteString("# Managed by `gh auth use`. Do not edit.\n")
	for idx, bind := range sorted {
		fmt.Fprintf(&b, "[gh-auth-binding %q]\n", strconv.Itoa(idx))
		fmt.Fprintf(&b, "\tidentity = %s\n", escapeGitConfigValue(bind.Identity))
		fmt.Fprintf(&b, "\thost = %s\n", escapeGitConfigValue(bind.Host))
		switch bind.Kind {
		case ScopeOwner:
			fmt.Fprintf(&b, "\towner = %s\n", escapeGitConfigValue(bind.Path))
		case ScopeDirectory:
			fmt.Fprintf(&b, "\tdirectory = %s\n", escapeGitConfigValue(bind.Path))
		default:
			fmt.Fprintf(&b, "\trepository = %s\n", escapeGitConfigValue(bind.Path))
		}

		var (
			id     Identity
			hasSSH bool
		)
		if identityLookup != nil {
			if loaded, ok := identityLookup(bind.Identity); ok {
				id = loaded
				hasSSH = loaded.SSHHost != "" && normSSHPath != ""
			}
		}

		var (
			credPath   string
			secondPath string
			directives []string
		)
		switch bind.Kind {
		case ScopeOwner:
			credPath = normalizeGitPath(isWindows, ownerCredPathFunc(bind.Host))
			secondPath = normalizeGitPath(isWindows, ownerAttrPathFunc(bind.Identity))
			directives = ownerIncludePatterns(bind.Host, bind.Path)
		case ScopeDirectory:
			credPath = normalizeGitPath(isWindows, credPathFunc(bind.Host))
			secondPath = normalizeGitPath(isWindows, identityPathFunc(bind.Identity))
			directives = directoryIncludePatterns(isWindows, bind.Path)
		default:
			credPath = normalizeGitPath(isWindows, credPathFunc(bind.Host))
			secondPath = normalizeGitPath(isWindows, identityPathFunc(bind.Identity))
			directives = repositoryIncludePatterns(isWindows, bind.Path)
		}
		for _, dir := range directives {
			fmt.Fprintf(&b, "[includeIf %s]\n", escapeGitConfigSubsection(dir))
			fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(credPath))
			fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(secondPath))
			if hasSSH {
				fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(normSSHPath))
			}
		}
		if bind.Kind == ScopeOwner && hasSSH {
			for _, dir := range ownerSSHIncludePatterns(bind.Host, bind.Path, id.SSHHost) {
				fmt.Fprintf(&b, "[includeIf %s]\n", escapeGitConfigSubsection(dir))
				fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(normSSHPath))
				fmt.Fprintf(&b, "\tpath = %s\n", escapeGitConfigValue(secondPath))
			}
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
		var gitName, gitEmail, sshHost string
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
		if raw := lastValue(s.values, "sshhost"); raw != "" {
			if err := ValidateSSHHost(raw); err != nil {
				return Identity{}, err
			}
			sshHost = raw
		}
		return Identity{
			Name:     name,
			Host:     host,
			Account:  account,
			GitName:  gitName,
			GitEmail: gitEmail,
			SSHHost:  sshHost,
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
		owner := lastValue(s.values, "owner")
		setCount := 0
		if dir != "" {
			setCount++
		}
		if repo != "" {
			setCount++
		}
		if owner != "" {
			setCount++
		}
		if setCount > 1 {
			return nil, fmt.Errorf("binding %q sets multiple scope targets", s.subsection)
		}
		switch {
		case owner != "":
			normOwner, err := NormalizeOwner(owner)
			if err != nil {
				return nil, fmt.Errorf("binding %q: %w", s.subsection, err)
			}
			bindings = append(bindings, Binding{
				Identity: idName,
				Host:     host,
				Kind:     ScopeOwner,
				Path:     normOwner,
			})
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
			return nil, fmt.Errorf("binding %q missing owner, directory, or repository", s.subsection)
		}
	}
	return sortBindings(isWindows, bindings), nil
}
