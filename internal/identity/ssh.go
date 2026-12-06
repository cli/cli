package identity

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	ghssh "github.com/cli/go-gh/v2/pkg/ssh"
)

const (
	// EnvIdentitySSHCommand preserves a caller's pre-existing GIT_SSH_COMMAND
	// when `gh` (for example `gh repo clone`) injects `gh auth git-ssh` into
	// GIT_SSH_COMMAND.
	EnvIdentitySSHCommand = "GH_IDENTITY_SSH_COMMAND"

	// EnvIdentitySSHIdentity carries an explicit identity name from `gh repo
	// clone` into follow-up fork upstream SSH fetches inside the newly cloned
	// repository when cloning from a repository-bound checkout.
	EnvIdentitySSHIdentity = "GH_IDENTITY_SSH_IDENTITY"

	// envGitSSHActive prevents recursive `gh auth git-ssh` loops even when an
	// underlying wrapper script or symlink invokes `gh auth git-ssh`.
	envGitSSHActive = "GH_AUTH_GIT_SSH_ACTIVE"
)

// SSHRouteOptions configures `gh auth git-ssh` routing via RouteSSHInvocation.
type SSHRouteOptions struct {
	Args          []string
	Store         *Store
	ScopeProvider authresolve.ScopeProvider
	AuthConfig    gh.AuthConfig
	GitClient     *git.Client
	Cwd           func() (string, error)
	EnvLookup     func(string) (string, bool)
	Translator    SSHTranslator
}

// SSHRouteResult describes the resolved underlying SSH command and final
// arguments to execute.
type SSHRouteResult struct {
	Command       []string
	Args          []string
	Rewritten     bool
	OriginalHost  string
	CanonicalHost string
	SSHHost       string
	Identity      string
}

type sshParsedInvocation struct {
	found         bool
	isConfigProbe bool
	destIdx       int
	dest          string
	host          string
	user          string
	isURI         bool
	parsedURI     *url.URL
	remoteArgs    []string
}

// parseSSHInvocation parses OpenSSH argv to locate the destination argument
// (index, hostname, optional username or ssh:// URI), whether OpenSSH's `-G`
// config probe flag is set, and trailing remote command arguments.
func parseSSHInvocation(args []string) sshParsedInvocation {
	isConfigProbe := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 >= len(args) {
				return sshParsedInvocation{isConfigProbe: isConfigProbe}
			}
			res := buildParsedSSHDest(args, i+1)
			res.isConfigProbe = isConfigProbe
			return res
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flags := arg[1:]
			consumesNext := false
			for j := 0; j < len(flags); j++ {
				if flags[j] == 'G' {
					isConfigProbe = true
				}
				if strings.IndexByte(sshArgTakingFlags, flags[j]) >= 0 {
					// If characters remain in this arg (e.g. -p22 or -oSendEnv=X),
					// they are the flag's argument; otherwise the next argv item is.
					if j+1 == len(flags) {
						consumesNext = true
					}
					break
				}
			}
			if consumesNext {
				i++
			}
			continue
		}
		res := buildParsedSSHDest(args, i)
		res.isConfigProbe = isConfigProbe
		return res
	}
	return sshParsedInvocation{isConfigProbe: isConfigProbe}
}

func buildParsedSSHDest(args []string, destIdx int) sshParsedInvocation {
	dest := args[destIdx]
	res := sshParsedInvocation{
		found:      true,
		destIdx:    destIdx,
		dest:       dest,
		remoteArgs: args[destIdx+1:],
	}
	if strings.HasPrefix(strings.ToLower(dest), "ssh://") {
		if u, err := url.Parse(dest); err == nil && u.Hostname() != "" {
			res.isURI = true
			res.parsedURI = u
			res.host = u.Hostname()
			if u.User != nil {
				res.user = u.User.Username()
			}
			return res
		}
	}
	if at := strings.LastIndexByte(dest, '@'); at >= 0 {
		res.user = dest[:at]
		res.host = dest[at+1:]
	} else {
		res.host = dest
	}
	return res
}

func rewriteSSHDestination(parsed sshParsedInvocation, newHost string, stripPort443 bool) string {
	if parsed.isURI && parsed.parsedURI != nil {
		u := *parsed.parsedURI
		port := u.Port()
		if port != "" && !(stripPort443 && port == "443") {
			u.Host = newHost + ":" + port
		} else {
			u.Host = newHost
		}
		return u.String()
	}
	if parsed.user != "" {
		return parsed.user + "@" + newHost
	}
	return newHost
}

// rewriteSSHArgs rewrites the SSH destination host to newHost. When the
// original destination was GitHub's SSH-over-443 endpoint (ssh.github.com or
// ssh.<tenant>.ghe.com) and newHost is not, it also strips `-p 443` / `-p443`
// (and `:443` on ssh:// URIs) so OpenSSH uses the alias's HostName/Port from
// ~/.ssh/config rather than connecting to port 443 on the rewritten host.
func rewriteSSHArgs(origArgs []string, parsed sshParsedInvocation, newHost string) []string {
	strip443 := isSSH443Host(parsed.host) && !isSSH443Host(newHost)
	out := make([]string, 0, len(origArgs))
	var newDestIdx int

	if !strip443 {
		out = append(out, origArgs...)
		newDestIdx = parsed.destIdx
	} else {
		for i := 0; i < parsed.destIdx; i++ {
			arg := origArgs[i]
			if arg == "--" {
				out = append(out, arg)
				continue
			}
			if strings.HasPrefix(arg, "-") && len(arg) > 1 {
				flags := arg[1:]
				handled := false
				for j := 0; j < len(flags); j++ {
					ch := flags[j]
					if strings.IndexByte(sshArgTakingFlags, ch) < 0 {
						continue
					}
					if ch == 'p' {
						rest := flags[j+1:]
						if rest == "443" {
							if j > 0 {
								out = append(out, "-"+flags[:j])
							}
							handled = true
						} else if rest == "" && i+1 < parsed.destIdx && origArgs[i+1] == "443" {
							if j > 0 {
								out = append(out, "-"+flags[:j])
							}
							i++ // consume "443"
							handled = true
						}
					} else if j+1 == len(flags) && i+1 < parsed.destIdx {
						// Preserve another arg-taking flag and its operand together.
						out = append(out, arg, origArgs[i+1])
						i++
						handled = true
					}
					break
				}
				if handled {
					continue
				}
			}
			out = append(out, arg)
		}
		newDestIdx = len(out)
		out = append(out, origArgs[parsed.destIdx:]...)
	}

	out[newDestIdx] = rewriteSSHDestination(parsed, newHost, strip443)
	return out
}

// extractSSHRemoteOwner extracts the normalized GitHub repository owner from
// the remote command arguments Git or Git LFS passes to ssh (such as
// `git-upload-pack 'acme/app.git'`, `git-receive-pack '/acme/app.git'`,
// `git-lfs-authenticate acme/app.git download`, or `git-lfs-transfer`).
func extractSSHRemoteOwner(remoteArgs []string) string {
	if len(remoteArgs) == 0 {
		return ""
	}
	var rawPath string
	if len(remoteArgs) == 1 {
		cmdStr := strings.TrimSpace(remoteArgs[0])
		if cmdName, rest, ok := splitLeadingGitRemoteCmd(cmdStr); ok && isGitRemoteService(cmdName) {
			rawPath = firstPOSIXShellWord(rest)
		}
	} else if isGitRemoteService(remoteArgs[0]) {
		rawPath = unquotePOSIXShellWord(remoteArgs[1])
	}
	if rawPath == "" {
		return ""
	}
	owner, ok := ExtractGitPathOwner(rawPath)
	if !ok {
		return ""
	}
	return owner
}

func splitLeadingGitRemoteCmd(s string) (string, string, bool) {
	idx := strings.IndexAny(s, " \t")
	if idx <= 0 {
		return "", "", false
	}
	cmdName := s[:idx]
	rest := strings.TrimSpace(s[idx+1:])
	if cmdName == "git" {
		// Handle `git upload-pack 'owner/repo.git'` form as well.
		idx2 := strings.IndexAny(rest, " \t")
		if idx2 <= 0 {
			return "", "", false
		}
		return "git-" + rest[:idx2], strings.TrimSpace(rest[idx2+1:]), true
	}
	return cmdName, rest, true
}

func isGitRemoteService(cmd string) bool {
	base := path.Base(strings.ReplaceAll(strings.Trim(cmd, `"'`), `\`, "/"))
	switch base {
	case "git-upload-pack", "git-receive-pack", "git-upload-archive",
		"git-lfs-authenticate", "git-lfs-transfer":
		return true
	default:
		return false
	}
}

// firstPOSIXShellWord extracts and unquotes the first POSIX shell word from s
// (handling single quotes, `'\”`, double quotes, and unquoted whitespace), so
// multi-argument remote commands such as `git-lfs-authenticate 'acme/app.git' download`
// return only the repository path (`acme/app.git`).
func firstPOSIXShellWord(s string) string {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return ""
	}
	var b strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
				continue
			}
			b.WriteByte(c)
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == '"' {
				inDouble = false
				continue
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t':
			return b.String()
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '\\':
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func unquotePOSIXShellWord(s string) string {
	return firstPOSIXShellWord(strings.TrimSpace(s))
}

// ResolveUnderlyingSSHCommand determines the underlying SSH executable and
// prefix flags to invoke from `gh auth git-ssh`, honoring
// GH_IDENTITY_SSH_COMMAND > non-self GIT_SSH_COMMAND > underlying non-managed
// core.sshCommand > GIT_SSH > default "ssh", while validating ssh.variant and
// preventing shell injection or recursion.
func ResolveUnderlyingSSHCommand(
	ctx context.Context,
	store *Store,
	gitClient *git.Client,
	cwd string,
	envLookup func(string) (string, bool),
) ([]string, error) {
	if envLookup == nil {
		envLookup = os.LookupEnv
	}
	if active, ok := envLookup(envGitSSHActive); ok && active == "1" {
		return nil, errors.New("recursive `gh auth git-ssh` invocation detected")
	}
	if variant, ok := envLookup("GIT_SSH_VARIANT"); ok && strings.TrimSpace(variant) != "" && !IsSupportedSSHVariant(variant) {
		return nil, fmt.Errorf("unsupported GIT_SSH_VARIANT %q; `gh auth git-ssh` requires OpenSSH-compatible `ssh` or `auto`", strings.TrimSpace(variant))
	}

	if raw, ok := envLookup(EnvIdentitySSHCommand); ok && strings.TrimSpace(raw) != "" {
		return ParseUnderlyingSSHCommand(raw)
	}
	if raw, ok := envLookup("GIT_SSH_COMMAND"); ok && strings.TrimSpace(raw) != "" && !isGHGitSSHValue(isWindowsPlatform, raw) {
		return ParseUnderlyingSSHCommand(raw)
	}

	// Inspect non-managed core.sshCommand and ssh.variant from Git config.
	if gitClient == nil {
		gitClient = &git.Client{}
	}
	if entries, err := listEffectiveGitConfig(ctx, gitClient, cwd); err == nil {
		var (
			lastUnderlyingCmd string
			lastVariant       string
		)
		for _, e := range entries {
			if store != nil && (store.IsManagedOrigin(e.origin) || isAuthIncludeEntry(store, e)) {
				continue
			}
			switch strings.ToLower(e.key) {
			case "core.sshcommand":
				if !isGHGitSSHValue(isWindowsPlatform, e.value) {
					lastUnderlyingCmd = e.value
				}
			case "ssh.variant":
				lastVariant = e.value
			}
		}
		if lastVariant != "" && !IsSupportedSSHVariant(lastVariant) {
			return nil, fmt.Errorf("unsupported Git ssh.variant %q; `gh auth git-ssh` requires OpenSSH-compatible `ssh` or `auto`", strings.TrimSpace(lastVariant))
		}
		if strings.TrimSpace(lastUnderlyingCmd) != "" {
			return ParseUnderlyingSSHCommand(lastUnderlyingCmd)
		}
	}

	if rawGitSSH, ok := envLookup("GIT_SSH"); ok && strings.TrimSpace(rawGitSSH) != "" {
		trimmed := strings.TrimSpace(rawGitSSH)
		if strings.ContainsAny(trimmed, "\r\n") {
			return nil, errors.New("invalid GIT_SSH value")
		}
		resolvedExe, err := validateSSHExecutablePath(isWindowsPlatform, trimmed)
		if err != nil {
			return nil, err
		}
		exeBase := path.Base(strings.ReplaceAll(resolvedExe, `\`, "/"))
		if exeBase == "gh" || (isWindowsPlatform && strings.EqualFold(exeBase, "gh.exe")) {
			return nil, errors.New("GIT_SSH cannot invoke `gh` recursively")
		}
		return []string{resolvedExe}, nil
	}

	return []string{"ssh"}, nil
}

// RouteSSHInvocation resolves the underlying SSH command and rewrites the SSH
// destination host ONLY when an active identity binding (or GH_ACCOUNT override)
// governs the target GitHub host/owner. Unbound hosts and remotes pass through
// unchanged; bound identities without SSHHost fail closed.
func RouteSSHInvocation(ctx context.Context, opts SSHRouteOptions) (SSHRouteResult, error) {
	envLookup := opts.EnvLookup
	if envLookup == nil {
		envLookup = os.LookupEnv
	}
	cwd := ""
	if opts.Cwd != nil {
		if dir, err := opts.Cwd(); err == nil {
			cwd = dir
		}
	}

	underlyingCmd, err := ResolveUnderlyingSSHCommand(ctx, opts.Store, opts.GitClient, cwd, envLookup)
	if err != nil {
		return SSHRouteResult{}, err
	}

	passThrough := func() SSHRouteResult {
		return SSHRouteResult{
			Command: underlyingCmd,
			Args:    slices.Clone(opts.Args),
		}
	}

	parsed := parseSSHInvocation(opts.Args)
	if !parsed.found || parsed.host == "" {
		return passThrough(), nil
	}
	// OpenSSH `-G` without a remote command is used by Git (`GIT_SSH_VARIANT=auto`)
	// to probe OpenSSH capabilities; always pass it through unchanged.
	if parsed.isConfigProbe && len(parsed.remoteArgs) == 0 {
		return passThrough(), nil
	}

	translator := opts.Translator
	if translator == nil {
		translator = ghssh.NewTranslator()
	}

	// Read only referenced bound identities first (never scanning unrelated or
	// malformed unused files in identities/) so unbound hosts like gitlab.com
	// pass through unchanged even if an unused identity file is corrupted.
	boundIDs := loadBoundIdentitiesBestEffort(opts.Store)

	canonicalHost, ok := canonicalizeSSHDestHost(parsed.host, translator, boundIDs)
	if !ok {
		return passThrough(), nil
	}

	owner := extractSSHRemoteOwner(parsed.remoteArgs)
	envAccount := ""
	if rawAcc, hasAcc := envLookup("GH_ACCOUNT"); hasAcc {
		envAccount = strings.TrimSpace(rawAcc)
	}
	hintIdentityName := ""
	if rawHint, hasHint := envLookup(EnvIdentitySSHIdentity); hasHint {
		hintIdentityName = strings.TrimSpace(rawHint)
	}

	// 1. When an authoritative environment token applies to canonicalHost AND
	// either GH_ACCOUNT or a bound SSH scope governs this target, fail closed
	// rather than falling back to OpenSSH's default key. Unbound hosts and
	// unbound remotes still pass through unchanged.
	if envTokenVar, hasEnvToken := authoritativeEnvTokenVarForSSH(opts.AuthConfig, canonicalHost, envLookup); hasEnvToken {
		if envAccount != "" && isKnownSSHHost(canonicalHost, opts.AuthConfig, boundIDs) {
			return SSHRouteResult{}, fmt.Errorf(
				"environment token (%s) overrides HTTP authentication for %s and cannot be applied to SSH; unset %s or use HTTPS remotes",
				envTokenVar, canonicalHost, envTokenVar,
			)
		}
		if hintIdentityName != "" && opts.Store != nil {
			if hintedID, hintErr := opts.Store.GetIdentity(hintIdentityName); hintErr == nil && strings.EqualFold(hintedID.Host, canonicalHost) {
				return SSHRouteResult{}, fmt.Errorf(
					"environment token (%s) overrides HTTP authentication for %s and cannot be applied to SSH; unset %s or use HTTPS remotes",
					envTokenVar, canonicalHost, envTokenVar,
				)
			}
		}
		if opts.ScopeProvider != nil {
			var (
				found    bool
				scopeErr error
			)
			if osp, hasOwner := opts.ScopeProvider.(authresolve.OwnerScopeProvider); hasOwner {
				_, found, scopeErr = osp.ResolveScopeForOwner(ctx, canonicalHost, owner)
			} else {
				_, found, scopeErr = opts.ScopeProvider.ResolveScope(ctx, canonicalHost)
			}
			if scopeErr != nil {
				return SSHRouteResult{}, scopeErr
			}
			if found {
				return SSHRouteResult{}, fmt.Errorf(
					"environment token (%s) overrides HTTP authentication for %s and cannot be applied to SSH; unset %s or use HTTPS remotes",
					envTokenVar, canonicalHost, envTokenVar,
				)
			}
		}
		res := passThrough()
		res.OriginalHost = parsed.host
		res.CanonicalHost = canonicalHost
		return res, nil
	}

	// 2. Explicit GH_ACCOUNT invocation override selects the matching logged-in
	// identity with SSHHost != "" for (canonicalHost, GH_ACCOUNT) on known hosts.
	if envAccount != "" {
		if !isKnownSSHHost(canonicalHost, opts.AuthConfig, boundIDs) {
			res := passThrough()
			res.OriginalHost = parsed.host
			res.CanonicalHost = canonicalHost
			return res, nil
		}
		allIDs, listErr := loadAllIdentitiesIfStore(opts.Store)
		if listErr != nil {
			return SSHRouteResult{}, listErr
		}
		return routeSSHForAccountOverride(underlyingCmd, opts.Args, parsed, canonicalHost, envAccount, opts.AuthConfig, allIDs)
	}

	// 3. Explicit identity hint propagated by `gh repo clone` (for example for a
	// fork's upstream fetch when cloning from a repository-bound checkout).
	if hintIdentityName != "" && opts.Store != nil {
		hintedID, hintErr := opts.Store.GetIdentity(hintIdentityName)
		if hintErr != nil {
			return SSHRouteResult{}, fmt.Errorf("loading identity %q from %s: %w", hintIdentityName, EnvIdentitySSHIdentity, hintErr)
		}
		if strings.EqualFold(hintedID.Host, canonicalHost) {
			if hintedID.SSHHost == "" {
				return SSHRouteResult{}, fmt.Errorf(
					"identity %q has no SSH host alias; run `gh auth identity edit %s --ssh-host <alias>`",
					hintedID.Name, hintedID.Name,
				)
			}
			if !isAccountLoggedInForSSH(opts.AuthConfig, canonicalHost, hintedID.Account) {
				return SSHRouteResult{}, &authresolve.AccountNotFoundError{
					Host:    canonicalHost,
					Account: hintedID.Account,
					Source:  authresolve.SourceFlag,
				}
			}
			allIDs, listErr := loadAllIdentitiesIfStore(opts.Store)
			if listErr != nil {
				return SSHRouteResult{}, listErr
			}
			if err := checkSSHHostCollision(allIDs, hintedID); err != nil {
				return SSHRouteResult{}, err
			}
			return SSHRouteResult{
				Command:       underlyingCmd,
				Args:          rewriteSSHArgs(opts.Args, parsed, hintedID.SSHHost),
				Rewritten:     true,
				OriginalHost:  parsed.host,
				CanonicalHost: canonicalHost,
				SSHHost:       hintedID.SSHHost,
				Identity:      hintedID.Name,
			}, nil
		}
	}

	// 4. Persistent repository / directory / owner binding via ScopeProvider.
	if opts.ScopeProvider == nil || opts.Store == nil {
		res := passThrough()
		res.OriginalHost = parsed.host
		res.CanonicalHost = canonicalHost
		return res, nil
	}

	var (
		match authresolve.ScopeMatch
		found bool
	)
	if osp, hasOwner := opts.ScopeProvider.(authresolve.OwnerScopeProvider); hasOwner {
		match, found, err = osp.ResolveScopeForOwner(ctx, canonicalHost, owner)
	} else {
		match, found, err = opts.ScopeProvider.ResolveScope(ctx, canonicalHost)
	}
	if err != nil {
		return SSHRouteResult{}, err
	}
	if !found {
		// Fail closed if a gist.<host> SSH remote runs inside a scope bound to
		// <host> (repository, directory, or owner), since --ssh-host aliases do
		// not route gist.<host> SSH remotes.
		if parentHost, isGist := strings.CutPrefix(canonicalHost, "gist."); isGist && parentHost != "" {
			if parentMatch, parentFound, parentErr := opts.ScopeProvider.ResolveScope(ctx, parentHost); parentErr != nil {
				return SSHRouteResult{}, parentErr
			} else if parentFound && (parentMatch.Source == authresolve.SourceRepository ||
				parentMatch.Source == authresolve.SourceDirectory ||
				parentMatch.Source == authresolve.SourceOwner) {
				return SSHRouteResult{}, fmt.Errorf(
					"scoped SSH binding for %s (identity %q) does not route %s SSH remotes; switch the gist remote to HTTPS or configure an identity for %s",
					parentHost, parentMatch.Identity, canonicalHost, canonicalHost,
				)
			}
		}
		res := passThrough()
		res.OriginalHost = parsed.host
		res.CanonicalHost = canonicalHost
		return res, nil
	}

	// Never infer an owner binding from cwd remotes when no remote repo path
	// was present in the SSH command.
	if owner == "" && match.Source == authresolve.SourceOwner {
		return SSHRouteResult{}, fmt.Errorf(
			"owner binding for %s requires a remote repository path; bind this repository directly with `gh auth use <identity>`",
			match.Host,
		)
	}

	id, err := opts.Store.GetIdentity(match.Identity)
	if err != nil {
		return SSHRouteResult{}, fmt.Errorf("loading bound identity %q: %w", match.Identity, err)
	}
	if id.SSHHost == "" {
		return SSHRouteResult{}, fmt.Errorf(
			"identity %q has no SSH host alias; run `gh auth identity edit %s --ssh-host <alias>`",
			id.Name, id.Name,
		)
	}
	if !isAccountLoggedInForSSH(opts.AuthConfig, canonicalHost, id.Account) {
		return SSHRouteResult{}, &authresolve.BoundAccountMissingError{
			Host:      id.Host,
			Account:   id.Account,
			Identity:  id.Name,
			Source:    match.Source,
			ScopePath: match.ScopePath,
		}
	}

	allIDs, listErr := loadAllIdentitiesIfStore(opts.Store)
	if listErr != nil {
		return SSHRouteResult{}, listErr
	}
	if err := checkSSHHostCollision(allIDs, id); err != nil {
		return SSHRouteResult{}, err
	}

	return SSHRouteResult{
		Command:       underlyingCmd,
		Args:          rewriteSSHArgs(opts.Args, parsed, id.SSHHost),
		Rewritten:     true,
		OriginalHost:  parsed.host,
		CanonicalHost: canonicalHost,
		SSHHost:       id.SSHHost,
		Identity:      id.Name,
	}, nil
}

func loadBoundIdentitiesBestEffort(store *Store) []Identity {
	if store == nil {
		return nil
	}
	snap, err := store.LoadSnapshotReadOnly()
	if err != nil || len(snap.Identities) == 0 {
		return nil
	}
	ids := make([]Identity, 0, len(snap.Identities))
	for _, id := range snap.Identities {
		ids = append(ids, id)
	}
	return ids
}

func loadAllIdentitiesIfStore(store *Store) ([]Identity, error) {
	if store == nil {
		return nil, nil
	}
	return store.ListIdentities()
}

func canonicalizeSSHDestHost(rawHost string, translator SSHTranslator, allIDs []Identity) (string, bool) {
	// Skip IPv6 bracket literals (not a GitHub hostname).
	if strings.HasPrefix(rawHost, "[") || strings.Contains(rawHost, ":") {
		return "", false
	}

	candidate := normalizeSSHRemoteHost(rawHost)
	if translator != nil {
		u := &url.URL{Scheme: "ssh", Host: rawHost}
		if tr := translator.Translate(u); tr != nil && tr.Hostname() != "" {
			if trHost := normalizeSSHRemoteHost(tr.Hostname()); trHost != "" {
				candidate = trHost
			}
		}
	}

	// If rawHost wasn't translated by ~/.ssh/config but matches a configured
	// identity's SSHHost alias uniquely to one GitHub host, map it back.
	if strings.EqualFold(candidate, normalizeSSHRemoteHost(rawHost)) {
		var aliasHosts []string
		for _, id := range allIDs {
			if id.SSHHost != "" && strings.EqualFold(id.SSHHost, rawHost) {
				if !slices.ContainsFunc(aliasHosts, func(h string) bool { return strings.EqualFold(h, id.Host) }) {
					aliasHosts = append(aliasHosts, id.Host)
				}
			}
		}
		if len(aliasHosts) == 1 {
			candidate = aliasHosts[0]
		}
	}

	norm, err := NormalizeHost(candidate)
	if err != nil {
		return "", false
	}
	return norm, true
}

func authoritativeEnvTokenVarForSSH(authCfg gh.AuthConfig, canonicalHost string, envLookup func(string) (string, bool)) (string, bool) {
	if authCfg != nil {
		if cred, ok := authCfg.EnvToken(canonicalHost); ok {
			src := cred.Source
			if src == "" {
				if strings.EqualFold(canonicalHost, "github.com") {
					src = "GH_TOKEN"
				} else {
					src = "GH_ENTERPRISE_TOKEN"
				}
			}
			return src, true
		}
		return "", false
	}
	if strings.EqualFold(canonicalHost, "github.com") {
		for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
			if v, ok := envLookup(k); ok && strings.TrimSpace(v) != "" {
				return k, true
			}
		}
		return "", false
	}
	for _, k := range []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if v, ok := envLookup(k); ok && strings.TrimSpace(v) != "" {
			return k, true
		}
	}
	return "", false
}

// isAccountLoggedInForSSH verifies that account is still saved on canonicalHost
// (checking case-equivalent host keys) so `gh auth logout` immediately blocks
// scoped SSH routing for that account as well as HTTPS.
func isAccountLoggedInForSSH(authCfg gh.AuthConfig, canonicalHost, account string) bool {
	if authCfg == nil {
		return true
	}
	for _, key := range explainMatchingHostKeys(authCfg, canonicalHost) {
		for _, u := range authCfg.UsersForHost(key) {
			if strings.EqualFold(u, account) {
				return true
			}
		}
		if activeUser, err := authCfg.ActiveUser(key); err == nil && strings.EqualFold(activeUser, account) {
			return true
		}
	}
	return false
}

func isKnownSSHHost(canonicalHost string, authCfg gh.AuthConfig, allIDs []Identity) bool {
	if strings.EqualFold(canonicalHost, "github.com") {
		return true
	}
	for _, id := range allIDs {
		if strings.EqualFold(id.Host, canonicalHost) {
			return true
		}
	}
	if authCfg != nil {
		if len(authCfg.UsersForHost(canonicalHost)) > 0 {
			return true
		}
		if user, err := authCfg.ActiveUser(canonicalHost); err == nil && user != "" {
			return true
		}
	}
	return false
}

func routeSSHForAccountOverride(
	underlyingCmd []string,
	origArgs []string,
	parsed sshParsedInvocation,
	canonicalHost, envAccount string,
	authCfg gh.AuthConfig,
	allIDs []Identity,
) (SSHRouteResult, error) {
	if !isAccountLoggedInForSSH(authCfg, canonicalHost, envAccount) {
		return SSHRouteResult{}, &authresolve.AccountNotFoundError{
			Host:    canonicalHost,
			Account: envAccount,
			Source:  authresolve.SourceEnvAccount,
		}
	}
	var (
		matchedIDs    []Identity
		uniqueAliases []string
	)
	for _, id := range allIDs {
		if !strings.EqualFold(id.Host, canonicalHost) || !strings.EqualFold(id.Account, envAccount) || id.SSHHost == "" {
			continue
		}
		matchedIDs = append(matchedIDs, id)
		if !slices.ContainsFunc(uniqueAliases, func(a string) bool { return strings.EqualFold(a, id.SSHHost) }) {
			uniqueAliases = append(uniqueAliases, id.SSHHost)
		}
	}
	if len(matchedIDs) == 0 {
		return SSHRouteResult{}, fmt.Errorf(
			"no identity with `--ssh-host` found for %s account %q; configure one with `gh auth identity edit <name> --ssh-host <alias>`",
			canonicalHost, envAccount,
		)
	}
	if len(uniqueAliases) > 1 {
		names := make([]string, 0, len(matchedIDs))
		for _, id := range matchedIDs {
			names = append(names, fmt.Sprintf("%s (%s)", id.Name, id.SSHHost))
		}
		return SSHRouteResult{}, fmt.Errorf(
			"multiple identities for %s account %q configure different SSH host aliases (%s)",
			canonicalHost, envAccount, strings.Join(names, ", "),
		)
	}

	chosen := matchedIDs[0]
	if err := checkSSHHostCollision(allIDs, chosen); err != nil {
		return SSHRouteResult{}, err
	}

	return SSHRouteResult{
		Command:       underlyingCmd,
		Args:          rewriteSSHArgs(origArgs, parsed, chosen.SSHHost),
		Rewritten:     true,
		OriginalHost:  parsed.host,
		CanonicalHost: canonicalHost,
		SSHHost:       chosen.SSHHost,
		Identity:      chosen.Name,
	}, nil
}

func checkSSHHostCollision(allIDs []Identity, chosen Identity) error {
	collisions := FindSSHHostCollisions(allIDs, chosen)
	if len(collisions) == 0 {
		return nil
	}
	other := collisions[0]
	return fmt.Errorf(
		"SSH host alias %q on identity %q (%s account %s) conflicts with identity %q (%s account %s); use distinct SSH host aliases for different accounts or hosts",
		chosen.SSHHost, chosen.Name, chosen.Host, chosen.Account, other.Name, other.Host, other.Account,
	)
}
