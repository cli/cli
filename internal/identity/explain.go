package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/authresolve"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghinstance"
	"github.com/cli/cli/v2/internal/text"
)

const (
	// ExplainLevelEnvToken identifies the authoritative environment-variable token tier.
	ExplainLevelEnvToken = "env_token"
	// ExplainLevelInvocationOverride identifies the GH_ACCOUNT override tier.
	ExplainLevelInvocationOverride = "invocation_override"
	// ExplainLevelRepositoryBinding identifies the persistent repository/worktree binding tier.
	ExplainLevelRepositoryBinding = "repository_binding"
	// ExplainLevelDirectoryBinding identifies the persistent directory-tree binding tier.
	ExplainLevelDirectoryBinding = "directory_binding"
	// ExplainLevelOwnerBinding identifies the persistent repository-owner binding tier.
	ExplainLevelOwnerBinding = "owner_binding"
	// ExplainLevelActiveAccount identifies the saved global active account tier.
	ExplainLevelActiveAccount = "active_account"

	// ExplainStatusEnvToken reports that an environment variable token is active.
	ExplainStatusEnvToken = "env token"
	// ExplainStatusLoggedIn reports that the account is logged in for the target host.
	ExplainStatusLoggedIn = StatusLoggedIn
	// ExplainStatusLoggedOut reports that the referenced account is not logged in.
	ExplainStatusLoggedOut = StatusLoggedOut

	// ScopeBareRepository identifies a bare Git repository in ExplainScope.Kind.
	ScopeBareRepository = "bare_repository"
	// ScopeSubmodule identifies a Git submodule in ExplainScope.Kind.
	ScopeSubmodule = "submodule"
	// ExplainStatusMissingIdentity reports that the bound identity file is missing or invalid.
	ExplainStatusMissingIdentity = "missing identity"
	// ExplainStatusError reports that authentication could not be resolved safely and fails closed.
	ExplainStatusError = "error"
	// ExplainStatusNone reports that no authentication source applies.
	ExplainStatusNone = "none"
)

// ExplainOptions configures read-only multi-account inspection via Explain.
type ExplainOptions struct {
	Store            *Store
	AuthConfig       gh.AuthConfig
	GitClient        *git.Client
	Cwd              func() (string, error)
	Hostname         string
	Owner            string
	EnvLookup        func(string) (string, bool)
	RepoRemoteHosts  func(context.Context, *git.Client, string) ([]string, error)
	DetectSSHRemotes func(context.Context, *git.Client, string, string) ([]SSHRemote, error)
}

// ExplainScope describes the working directory and Git repository context.
type ExplainScope struct {
	Kind       string `json:"kind"`
	Path       string `json:"path,omitempty"`
	Worktree   string `json:"worktree,omitempty"`
	IsWorktree bool   `json:"isWorktree,omitempty"`
	InRepo     bool   `json:"inRepo"`
}

// ExplainEffective summarizes the winning authentication source for Host.
type ExplainEffective struct {
	// Source identifies the winning precedence tier using the Explain display/JSON
	// vocabulary (ExplainLevel*, plus ExplainStatusError or ExplainStatusNone)
	// rather than authresolve.Source enum values.
	Source     string `json:"source"`
	Account    string `json:"account,omitempty"`
	Identity   string `json:"identity,omitempty"`
	SSHHost    string `json:"sshHost,omitempty"`
	EnvVar     string `json:"envVar,omitempty"`
	ScopePath  string `json:"scopePath,omitempty"`
	ConfigFile string `json:"configFile,omitempty"`
	Status     string `json:"status"`
}

// ExplainShadowedScope records a less-specific directory binding shadowed by a
// deeper directory binding for the same host.
type ExplainShadowedScope struct {
	Identity   string `json:"identity"`
	Account    string `json:"account,omitempty"`
	ScopePath  string `json:"scopePath"`
	ConfigFile string `json:"configFile,omitempty"`
	Status     string `json:"status"`
}

// ExplainPrecedenceLevel describes one tier in the 6-level multi-account
// precedence trace.
type ExplainPrecedenceLevel struct {
	Level          string                 `json:"level"`
	Active         bool                   `json:"active"`
	Present        bool                   `json:"present"`
	EnvVar         string                 `json:"envVar,omitempty"`
	Account        string                 `json:"account,omitempty"`
	Identity       string                 `json:"identity,omitempty"`
	Status         string                 `json:"status,omitempty"`
	ScopePath      string                 `json:"scopePath,omitempty"`
	ConfigFile     string                 `json:"configFile,omitempty"`
	Detail         string                 `json:"detail,omitempty"`
	ShadowedScopes []ExplainShadowedScope `json:"shadowedScopes,omitempty"`
}

// ExplainGitEntry is a sanitized effective Git config entry observed from live
// `git config`.
type ExplainGitEntry struct {
	Scope    string `json:"scope"`
	Origin   string `json:"origin"`
	Key      string `json:"key"`
	Value    string `json:"value"`
	IsGH     bool   `json:"isGh,omitempty"`
	Redacted bool   `json:"redacted,omitempty"`
}

// ExplainGitConflict is a sanitized blocking Git credential conflict.
type ExplainGitConflict struct {
	Scope  string `json:"scope"`
	Origin string `json:"origin"`
	Key    string `json:"key"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

// ExplainSSHRemote is a sanitized SSH remote targeting Host.
type ExplainSSHRemote struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Host      string `json:"host"`
	RoutedVia string `json:"routedVia,omitempty"`
}

// ExplainGitProvenance reports live observed Git credential configuration,
// scoped Git attribution when active, and SSH remote checks for Host in the
// current directory.
type ExplainGitProvenance struct {
	Available              bool                 `json:"available"`
	UnavailableReason      string               `json:"unavailableReason,omitempty"`
	AuthConfigIncluded     bool                 `json:"authConfigIncluded"`
	AuthConfigIncludeOwner string               `json:"authConfigIncludeOrigin,omitempty"`
	AuthConfigPath         string               `json:"authConfigPath,omitempty"`
	EffectiveUsername      *ExplainGitEntry     `json:"effectiveUsername,omitempty"`
	UseHTTPPath            *ExplainGitEntry     `json:"useHttpPath,omitempty"`
	UserName               *ExplainGitEntry     `json:"userName,omitempty"`
	UserEmail              *ExplainGitEntry     `json:"userEmail,omitempty"`
	SSHCommand             *ExplainGitEntry     `json:"sshCommand,omitempty"`
	SSHVariant             *ExplainGitEntry     `json:"sshVariant,omitempty"`
	CredentialHelpers      []ExplainGitEntry    `json:"credentialHelpers,omitempty"`
	ConditionalHelpers     []ExplainGitEntry    `json:"conditionalHelpers,omitempty"`
	BlockingConflicts      []ExplainGitConflict `json:"blockingConflicts,omitempty"`
	SSHRemotes             []ExplainSSHRemote   `json:"sshRemotes,omitempty"`
}

// ExplainReport is the complete read-only multi-account precedence trace and
// live Git config provenance for a directory and host.
type ExplainReport struct {
	Host       string                   `json:"host"`
	Cwd        string                   `json:"cwd"`
	Scope      ExplainScope             `json:"scope"`
	Effective  ExplainEffective         `json:"effective"`
	Precedence []ExplainPrecedenceLevel `json:"precedence"`
	Git        ExplainGitProvenance     `json:"git"`
	Warnings   []string                 `json:"warnings,omitempty"`
}

// Explain performs a purely read-only inspection of multi-account precedence
// and live Git credential configuration for the current directory and target
// host. It never modifies files on disk, never contacts OAuth refresh
// endpoints, and never includes secret token values or raw shell helper bodies
// in the returned report.
func Explain(ctx context.Context, opts ExplainOptions) (ExplainReport, error) {
	rawCwd, err := opts.Cwd()
	if err != nil {
		return ExplainReport{}, err
	}
	cwdCanon, err := CanonicalizeFSPath(rawCwd)
	if err != nil {
		return ExplainReport{}, err
	}

	var normOwner string
	if strings.TrimSpace(opts.Owner) != "" {
		normOwner, err = NormalizeOwner(opts.Owner)
		if err != nil {
			return ExplainReport{}, err
		}
	}

	probe, probeErr := probeGitRepo(ctx, opts.GitClient, cwdCanon)
	scope := buildExplainScope(cwdCanon, probe, probeErr == nil)

	// Load bindings lock-free without creating identities.lock and without
	// aborting early so higher-precedence env_token and GH_ACCOUNT overrides
	// still resolve even if auth.gitconfig is unreadable or on read-only dirs.
	snap, snapErr := opts.Store.LoadSnapshotReadOnly()

	host, err := resolveExplainHost(ctx, opts, cwdCanon, scope, snap, probe, probeErr == nil)
	if err != nil {
		return ExplainReport{}, err
	}

	report := ExplainReport{
		Host:  host,
		Cwd:   cwdCanon,
		Scope: scope,
	}

	var warnings []string
	addWarning := func(msg string) {
		if msg != "" && !slices.Contains(warnings, msg) {
			warnings = append(warnings, msg)
		}
	}

	if mappedHost := api.CredentialHost(host, opts.AuthConfig.HostForAPIHost, func(h string) bool {
		return opts.AuthConfig.ActiveToken(h).Token != ""
	}); !strings.EqualFold(mappedHost, host) {
		addWarning(fmt.Sprintf("%[1]s is configured as api_host for %[2]s; API calls may authenticate as %[2]s while Git HTTPS credentials target %[1]s directly",
			host, mappedHost))
	}

	authDisplayPath := opts.Store.AuthConfigPath()
	if canonAuth, canonErr := CanonicalizeFSPath(authDisplayPath); canonErr == nil {
		authDisplayPath = canonAuth
	}

	// Build all 6 precedence tiers in order.
	envLevel := evalEnvTokenLevel(opts.AuthConfig, host)
	overrideLevel, ghAccountRaw := evalInvocationOverrideLevel(opts.AuthConfig, opts.EnvLookup, host)

	var (
		repoLevel         ExplainPrecedenceLevel
		repoBindingBroken string
		dirLevel          ExplainPrecedenceLevel
		dirBindingBroken  string
		ownerLevel        ExplainPrecedenceLevel
		ownerBindingWarn  string
		scopeUnavailable  bool
	)

	if snapErr != nil {
		repoLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelRepositoryBinding,
			Detail: "could not load identity bindings",
		}
		dirLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelDirectoryBinding,
			Detail: "could not load identity bindings",
		}
		ownerLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelOwnerBinding,
			Detail: "could not load identity bindings",
		}
		addWarning(fmt.Sprintf("could not load identity bindings from %s (invalid or unreadable config)", authDisplayPath))
		scopeUnavailable = true
	} else if probeErr != nil && hasHostBindings(snap, host) && (normOwner == "" || hasPathHostBindings(snap, host)) {
		// ScopeProvider.ResolveScope fails closed when bindings exist for host
		// and repository probing fails; do not fall through to directory, owner,
		// or active account as if cwd were outside a repository.
		repoLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelRepositoryBinding,
			Detail: "repository scope could not be inspected",
		}
		dirLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelDirectoryBinding,
			Detail: "repository scope could not be inspected",
		}
		ownerLevel = ExplainPrecedenceLevel{
			Level:  ExplainLevelOwnerBinding,
			Detail: "repository scope could not be inspected",
		}
		addWarning(fmt.Sprintf("could not inspect Git repository scope for %s while bindings exist; `gh` fails closed instead of falling back to the active account", host))
		scopeUnavailable = true
	} else {
		repoLevel, repoBindingBroken = evalRepositoryBindingLevel(opts.Store, opts.AuthConfig, snap, host, probe, probeErr == nil)
		dirLevel, dirBindingBroken = evalDirectoryBindingLevel(opts.Store, opts.AuthConfig, snap, host, cwdCanon, probe, probeErr == nil)
		ownerLevel, ownerBindingWarn = evalOwnerBindingLevel(ctx, opts.Store, opts.AuthConfig, opts.GitClient, snap, host, normOwner, cwdCanon, probe, probeErr == nil)
	}
	activeLevel := evalActiveAccountLevel(opts.AuthConfig, host)

	// Determine the single winning tier.
	var effective ExplainEffective
	switch {
	case envLevel.Present:
		envLevel.Active = true
		effective = ExplainEffective{
			Source: ExplainLevelEnvToken,
			EnvVar: envLevel.EnvVar,
			Status: ExplainStatusEnvToken,
		}
		if overrideLevel.Present {
			overrideLevel.Detail = fmt.Sprintf("overridden by %s", envLevel.EnvVar)
			addWarning(fmt.Sprintf("ignoring %s %q for %s because %s is set", overrideLevel.EnvVar, ghAccountRaw, host, envLevel.EnvVar))
		}
	case overrideLevel.Present:
		overrideLevel.Active = true
		effective = ExplainEffective{
			Source:  ExplainLevelInvocationOverride,
			Account: overrideLevel.Account,
			EnvVar:  overrideLevel.EnvVar,
			Status:  overrideLevel.Status,
		}
		if overrideLevel.Status == ExplainStatusLoggedOut {
			addWarning(fmt.Sprintf("%s %q is not logged in on %[3]s; run `gh auth login --hostname %[3]s`", overrideLevel.EnvVar, ghAccountRaw, host))
		}
	case scopeUnavailable:
		effective = ExplainEffective{
			Source: ExplainStatusError,
			Status: ExplainStatusError,
		}
	case repoLevel.Present:
		repoLevel.Active = true
		effective = ExplainEffective{
			Source:     ExplainLevelRepositoryBinding,
			Account:    repoLevel.Account,
			Identity:   repoLevel.Identity,
			ScopePath:  repoLevel.ScopePath,
			ConfigFile: repoLevel.ConfigFile,
			Status:     repoLevel.Status,
		}
	case dirLevel.Present:
		dirLevel.Active = true
		effective = ExplainEffective{
			Source:     ExplainLevelDirectoryBinding,
			Account:    dirLevel.Account,
			Identity:   dirLevel.Identity,
			ScopePath:  dirLevel.ScopePath,
			ConfigFile: dirLevel.ConfigFile,
			Status:     dirLevel.Status,
		}
	case ownerLevel.Present:
		ownerLevel.Active = true
		if ownerLevel.Status == ExplainStatusError {
			effective = ExplainEffective{
				Source: ExplainStatusError,
				Status: ExplainStatusError,
			}
		} else {
			effective = ExplainEffective{
				Source:     ExplainLevelOwnerBinding,
				Account:    ownerLevel.Account,
				Identity:   ownerLevel.Identity,
				ScopePath:  ownerLevel.ScopePath,
				ConfigFile: ownerLevel.ConfigFile,
				Status:     ownerLevel.Status,
			}
		}
	case activeLevel.Present:
		activeLevel.Active = true
		effective = ExplainEffective{
			Source:  ExplainLevelActiveAccount,
			Account: activeLevel.Account,
			Status:  activeLevel.Status,
		}
	default:
		effective = ExplainEffective{
			Source: ExplainStatusNone,
			Status: ExplainStatusNone,
		}
	}

	// Record override and broken-binding warnings.
	if repoLevel.Present {
		if envLevel.Active {
			addWarning(fmt.Sprintf("%s is set for %s and overrides repository binding to identity %q (%s)",
				envLevel.EnvVar, host, repoLevel.Identity, formatIdentityAccountSummary(repoLevel.Account, repoLevel.Status)))
		} else if overrideLevel.Active {
			addWarning(fmt.Sprintf("%s %q overrides repository binding to identity %q (%s) for %s",
				overrideLevel.EnvVar, overrideLevel.Account, repoLevel.Identity, formatIdentityAccountSummary(repoLevel.Account, repoLevel.Status), host))
		}
		if repoBindingBroken != "" {
			addWarning(repoBindingBroken)
		}
	} else if dirLevel.Present {
		if envLevel.Active {
			addWarning(fmt.Sprintf("%s is set for %s and overrides directory binding to identity %q (%s)",
				envLevel.EnvVar, host, dirLevel.Identity, formatIdentityAccountSummary(dirLevel.Account, dirLevel.Status)))
		} else if overrideLevel.Active {
			addWarning(fmt.Sprintf("%s %q overrides directory binding to identity %q (%s) for %s",
				overrideLevel.EnvVar, overrideLevel.Account, dirLevel.Identity, formatIdentityAccountSummary(dirLevel.Account, dirLevel.Status), host))
		}
		if dirBindingBroken != "" {
			addWarning(dirBindingBroken)
		}
	} else if ownerLevel.Present {
		if ownerLevel.Status != ExplainStatusError {
			if envLevel.Active {
				addWarning(fmt.Sprintf("%s is set for %s and overrides owner binding (%s) to identity %q (%s)",
					envLevel.EnvVar, host, ownerLevel.ScopePath, ownerLevel.Identity, formatIdentityAccountSummary(ownerLevel.Account, ownerLevel.Status)))
			} else if overrideLevel.Active {
				addWarning(fmt.Sprintf("GH_ACCOUNT %q overrides owner binding (%s) to identity %q (%s) for %s",
					overrideLevel.Account, ownerLevel.ScopePath, ownerLevel.Identity, formatIdentityAccountSummary(ownerLevel.Account, ownerLevel.Status), host))
			}
		}
		if ownerBindingWarn != "" {
			addWarning(ownerBindingWarn)
		}
	}

	// Verify stored credentials directly and read-only for the winning account.
	if errMsg := verifyEffectiveCredentialReadOnly(opts.AuthConfig, host, effective); errMsg != "" {
		addWarning(errMsg)
	}

	report.Effective = effective
	report.Precedence = []ExplainPrecedenceLevel{
		envLevel,
		overrideLevel,
		repoLevel,
		dirLevel,
		ownerLevel,
		activeLevel,
	}

	// Inspect live Git configuration and SSH remotes (read-only, degrades gracefully).
	var (
		hasBinding    bool
		boundIdentity string
		boundAccount  string
		boundStatus   string
	)
	if repoLevel.Present {
		hasBinding = true
		boundIdentity = repoLevel.Identity
		boundAccount = repoLevel.Account
		boundStatus = repoLevel.Status
	} else if dirLevel.Present {
		hasBinding = true
		boundIdentity = dirLevel.Identity
		boundAccount = dirLevel.Account
		boundStatus = dirLevel.Status
	} else if ownerLevel.Present && ownerLevel.Status != ExplainStatusError {
		hasBinding = true
		boundIdentity = ownerLevel.Identity
		boundAccount = ownerLevel.Account
		boundStatus = ownerLevel.Status
	}

	bindingGoverns := effective.Source == ExplainLevelRepositoryBinding ||
		effective.Source == ExplainLevelDirectoryBinding ||
		effective.Source == ExplainLevelOwnerBinding
	var boundID Identity
	if hasBinding {
		boundID = snap.Identities[boundIdentity]
		if bindingGoverns && boundID.SSHHost != "" {
			report.Effective.SSHHost = boundID.SSHHost
		}
	}
	ownerGoverns := effective.Source == ExplainLevelOwnerBinding
	boundOwner := ""
	if ownerGoverns {
		boundOwner = ownerLevel.ScopePath
	}
	ownerGlobalOnly := false
	if normOwner != "" && ownerGoverns {
		if !scope.InRepo {
			ownerGlobalOnly = true
		} else {
			matchesCwdOwner := false
			if remoteOwners, err := RepoHTTPSRemoteOwners(ctx, opts.GitClient, cwdCanon, host); err == nil && slices.ContainsFunc(remoteOwners, func(o string) bool {
				return strings.EqualFold(o, normOwner)
			}) {
				matchesCwdOwner = true
			}
			if !matchesCwdOwner && boundID.SSHHost != "" {
				if sshOwners, err := RepoSSHRemoteOwners(ctx, opts.GitClient, cwdCanon, host, boundID.SSHHost); err == nil && slices.ContainsFunc(sshOwners, func(o string) bool {
					return strings.EqualFold(o, normOwner)
				}) {
					matchesCwdOwner = true
				}
			}
			if !matchesCwdOwner {
				ownerGlobalOnly = true
			}
		}
	}
	gitProv, gitWarnings, inheritedNameOrigin, inheritedEmailOrigin := inspectLiveGitProvenance(ctx, opts, liveGitProvenanceInput{
		cwdCanon:        cwdCanon,
		host:            host,
		scope:           scope,
		hasBinding:      hasBinding,
		bindingGoverns:  bindingGoverns,
		ownerGoverns:    ownerGoverns,
		ownerGlobalOnly: ownerGlobalOnly,
		boundOwner:      boundOwner,
		boundIdentity:   boundIdentity,
		boundAccount:    boundAccount,
		boundStatus:     boundStatus,
		boundID:         boundID,
	})
	report.Git = gitProv
	for _, w := range gitWarnings {
		addWarning(w)
	}
	for _, w := range checkGitAttributionEnvOverrides(opts.EnvLookup, hasBinding, boundID, inheritedNameOrigin, inheritedEmailOrigin) {
		addWarning(w)
	}
	if scope.InRepo && !ownerGlobalOnly {
		if w := detectMultiOwnerAttributionWarning(ctx, opts.GitClient, snap, cwdCanon, probe, probeErr == nil, gitProv); w != "" {
			addWarning(w)
		}
	}
	if hasBinding && boundID.SSHHost != "" {
		if collisions, colErr := opts.Store.FindSSHHostCollisions(boundID); colErr == nil && len(collisions) > 0 {
			for _, other := range collisions {
				addWarning(fmt.Sprintf(
					"SSH host alias %q on identity %q conflicts with identity %q (%s account %s); SSH routing will fail closed",
					boundID.SSHHost, boundID.Name, other.Name, other.Host, other.Account,
				))
			}
		}
	}
	report.Warnings = warnings
	return report, nil
}

// ResolveHostOptions configures ResolveTargetHost.
type ResolveHostOptions struct {
	AuthConfig       gh.AuthConfig
	GitClient        *git.Client
	FlagHost         string
	InRepo           bool
	RepoDir          string
	PreserveGistHost func(host string) bool
	IgnoreRemoteErr  bool
	ActionVerb       string
	RepoRemoteHosts  func(context.Context, *git.Client, string) ([]string, error)
}

// ResolveTargetHost determines the canonical GitHub hostname from an explicit
// flag, single-host repository remotes, or the configured default host.
func ResolveTargetHost(ctx context.Context, opts ResolveHostOptions) (string, error) {
	if strings.TrimSpace(opts.FlagHost) != "" {
		return NormalizeHost(opts.FlagHost)
	}
	if opts.InRepo {
		hosts, err := opts.RepoRemoteHosts(ctx, opts.GitClient, opts.RepoDir)
		if err != nil {
			if !opts.IgnoreRemoteErr {
				return "", err
			}
		} else {
			mapped, mapErr := mapRemoteHostsWithPreserve(opts.AuthConfig, hosts, opts.PreserveGistHost)
			if mapErr != nil {
				return "", mapErr
			}
			if len(mapped) == 1 {
				return mapped[0], nil
			}
			if len(mapped) > 1 {
				action := opts.ActionVerb
				if action == "" {
					action = "target"
				}
				return "", fmt.Errorf("repository has remotes on multiple hosts (%s); specify `--hostname` to choose which host to %s", strings.Join(mapped, ", "), action)
			}
		}
	}
	rawHost, _ := opts.AuthConfig.DefaultHost()
	if rawHost == "" {
		rawHost = ghinstance.Default()
	}
	host, err := NormalizeHost(rawHost)
	if err != nil {
		return "", fmt.Errorf("invalid default hostname %q: %w", rawHost, err)
	}
	return host, nil
}

func mapRemoteHostsWithPreserve(authCfg gh.AuthConfig, hosts []string, preserveGistHost func(string) bool) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	for _, raw := range hosts {
		norm, err := NormalizeHost(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid remote hostname %q: %w", raw, err)
		}
		if parent, ok := authresolve.GistParentHost(norm); ok && !authCfg.HasStoredHostConfig(norm) {
			if gistHost, hasGist := GistCredentialHost(parent); hasGist && gistHost == norm {
				if preserveGistHost == nil || !preserveGistHost(norm) {
					norm = parent
				}
			}
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}

func hasHostBindings(snap StoreSnapshot, host string) bool {
	for _, b := range snap.Bindings {
		if strings.EqualFold(b.Host, host) {
			return true
		}
	}
	return false
}

func hasPathHostBindings(snap StoreSnapshot, host string) bool {
	for _, b := range snap.Bindings {
		if b.Kind != ScopeOwner && strings.EqualFold(b.Host, host) {
			return true
		}
	}
	return false
}

// hasMatchingHostBinding reports whether snap has a persistent repository or
// directory binding for host that actually matches the current working context.
func hasMatchingHostBinding(snap StoreSnapshot, host, cwdCanon string, probe rawRepoRevParse, probed bool) bool {
	if probed && probe.inRepo && (probe.isBare || probe.isModuleSubmodule) {
		return false
	}
	candidate := cwdCanon
	if probed && probe.inRepo {
		candidate = probe.mainWorktreeRoot
	}
	for _, b := range snap.Bindings {
		if !strings.EqualFold(b.Host, host) {
			continue
		}
		if b.Kind == ScopeRepository && probed && probe.inRepo && pathsEqual(isWindowsPlatform, b.Path, probe.commonDir) {
			return true
		}
		if b.Kind == ScopeDirectory && candidate != "" && pathIsWithin(isWindowsPlatform, candidate, b.Path) {
			return true
		}
	}
	return false
}

func buildExplainScope(cwdCanon string, probe rawRepoRevParse, probed bool) ExplainScope {
	if !probed || !probe.inRepo {
		return ExplainScope{
			Kind:   string(ScopeDirectory),
			Path:   cwdCanon,
			InRepo: false,
		}
	}
	if probe.isBare {
		return ExplainScope{
			Kind:   ScopeBareRepository,
			Path:   probe.commonDir,
			InRepo: true,
		}
	}
	if probe.isModuleSubmodule {
		return ExplainScope{
			Kind:   ScopeSubmodule,
			Path:   probe.gitDir,
			InRepo: true,
		}
	}
	return ExplainScope{
		Kind:       string(ScopeRepository),
		Path:       probe.commonDir,
		Worktree:   probe.mainWorktreeRoot,
		IsWorktree: !pathsEqual(isWindowsPlatform, probe.gitDir, probe.commonDir),
		InRepo:     true,
	}
}

func resolveExplainHost(ctx context.Context, opts ExplainOptions, cwdCanon string, scope ExplainScope, snap StoreSnapshot, probe rawRepoRevParse, probed bool) (string, error) {
	return ResolveTargetHost(ctx, ResolveHostOptions{
		AuthConfig: opts.AuthConfig,
		GitClient:  opts.GitClient,
		FlagHost:   opts.Hostname,
		InRepo:     scope.InRepo,
		RepoDir:    cwdCanon,
		PreserveGistHost: func(h string) bool {
			return hasMatchingHostBinding(snap, h, cwdCanon, probe, probed)
		},
		IgnoreRemoteErr: true,
		ActionVerb:      "explain",
		RepoRemoteHosts: opts.RepoRemoteHosts,
	})
}

func evalEnvTokenLevel(authCfg gh.AuthConfig, host string) ExplainPrecedenceLevel {
	level := ExplainPrecedenceLevel{Level: ExplainLevelEnvToken}
	if cred, ok := authCfg.EnvToken(host); ok {
		level.Present = true
		level.EnvVar = cred.Source
		level.Status = ExplainStatusEnvToken
	}
	return level
}

func evalInvocationOverrideLevel(authCfg gh.AuthConfig, envLookup func(string) (string, bool), host string) (ExplainPrecedenceLevel, string) {
	level := ExplainPrecedenceLevel{Level: ExplainLevelInvocationOverride}
	raw, ok := envLookup(authresolve.AccountEnvVar)
	trimmed := strings.TrimSpace(raw)
	if !ok || trimmed == "" {
		return level, ""
	}
	level.Present = true
	level.EnvVar = authresolve.AccountEnvVar
	if canonical, loggedIn := matchLoggedInUserOnHost(authCfg, host, trimmed); loggedIn {
		level.Account = canonical
		level.Status = ExplainStatusLoggedIn
	} else {
		level.Account = trimmed
		level.Status = ExplainStatusLoggedOut
	}
	return level, trimmed
}

func evalRepositoryBindingLevel(
	store *Store,
	authCfg gh.AuthConfig,
	snap StoreSnapshot,
	host string,
	probe rawRepoRevParse,
	probed bool,
) (ExplainPrecedenceLevel, string) {
	level := ExplainPrecedenceLevel{Level: ExplainLevelRepositoryBinding}
	if !probed || !probe.inRepo {
		return level, ""
	}
	if probe.isBare {
		level.Detail = "bare repositories are excluded from persistent bindings"
		return level, ""
	}
	if probe.isModuleSubmodule {
		level.Detail = "submodules are excluded from persistent bindings"
		return level, ""
	}

	for _, b := range snap.Bindings {
		if b.Kind != ScopeRepository || !strings.EqualFold(b.Host, host) {
			continue
		}
		if !pathsEqual(isWindowsPlatform, b.Path, probe.commonDir) {
			continue
		}
		level.Present = true
		level.Identity = b.Identity
		level.ScopePath = b.Path
		level.ConfigFile = store.IdentityPath(b.Identity)
		status, account, warning := resolveBindingAccountState(store, authCfg, snap, b)
		level.Account = account
		level.Status = status
		return level, warning
	}
	return level, ""
}

func evalDirectoryBindingLevel(
	store *Store,
	authCfg gh.AuthConfig,
	snap StoreSnapshot,
	host, cwdCanon string,
	probe rawRepoRevParse,
	probed bool,
) (ExplainPrecedenceLevel, string) {
	level := ExplainPrecedenceLevel{Level: ExplainLevelDirectoryBinding}
	if probed && probe.inRepo && (probe.isBare || probe.isModuleSubmodule) {
		return level, ""
	}

	candidate := cwdCanon
	if probed && probe.inRepo {
		if probe.mainWorktreeRoot == "" {
			return level, ""
		}
		candidate = probe.mainWorktreeRoot
	}

	var matched []Binding
	for _, b := range snap.Bindings {
		if b.Kind != ScopeDirectory || !strings.EqualFold(b.Host, host) {
			continue
		}
		if pathIsWithin(isWindowsPlatform, candidate, b.Path) {
			matched = append(matched, b)
		}
	}
	if len(matched) == 0 {
		return level, ""
	}

	sort.Slice(matched, func(i, j int) bool {
		di := pathDepth(isWindowsPlatform, matched[i].Path)
		dj := pathDepth(isWindowsPlatform, matched[j].Path)
		if di != dj {
			return di > dj
		}
		return matched[i].Path > matched[j].Path
	})

	deepest := matched[0]
	level.Present = true
	level.Identity = deepest.Identity
	level.ScopePath = deepest.Path
	level.ConfigFile = store.IdentityPath(deepest.Identity)
	status, account, warning := resolveBindingAccountState(store, authCfg, snap, deepest)
	level.Account = account
	level.Status = status

	for _, anc := range matched[1:] {
		ancStatus, ancAccount, _ := resolveBindingAccountState(store, authCfg, snap, anc)
		level.ShadowedScopes = append(level.ShadowedScopes, ExplainShadowedScope{
			Identity:   anc.Identity,
			Account:    ancAccount,
			ScopePath:  anc.Path,
			ConfigFile: store.IdentityPath(anc.Identity),
			Status:     ancStatus,
		})
	}
	return level, warning
}

func evalOwnerBindingLevel(
	ctx context.Context,
	store *Store,
	authCfg gh.AuthConfig,
	gitClient *git.Client,
	snap StoreSnapshot,
	host, explicitOwner, cwdCanon string,
	probe rawRepoRevParse,
	probed bool,
) (ExplainPrecedenceLevel, string) {
	level := ExplainPrecedenceLevel{Level: ExplainLevelOwnerBinding}

	var ownerBindings []Binding
	for _, b := range snap.Bindings {
		if b.Kind == ScopeOwner && strings.EqualFold(b.Host, host) {
			ownerBindings = append(ownerBindings, b)
		}
	}

	if explicitOwner != "" {
		for _, b := range ownerBindings {
			if strings.EqualFold(b.Path, explicitOwner) {
				level.Present = true
				level.Identity = b.Identity
				level.ScopePath = b.Path
				level.ConfigFile = store.IdentityPath(b.Identity)
				status, account, warning := resolveBindingAccountState(store, authCfg, snap, b)
				level.Account = account
				level.Status = status
				return level, warning
			}
		}
		level.Detail = fmt.Sprintf("no owner binding for %q on %s", explicitOwner, host)
		return level, ""
	}

	if !probed || !probe.inRepo {
		return level, ""
	}
	if len(ownerBindings) == 0 {
		return level, ""
	}

	remoteOwners, err := RepoHTTPSRemoteOwners(ctx, gitClient, cwdCanon, host)
	if err != nil {
		return level, ""
	}
	chosen, matchErr := matchUniqueOwnerBinding(ownerBindings, snap.Identities, host, remoteOwners, func() ([]string, error) {
		urls, fetchErr := readRepoFetchRemoteURLs(ctx, gitClient, cwdCanon)
		if fetchErr != nil {
			return nil, nil //nolint:nilerr
		}
		return urls, nil
	})
	if matchErr != nil {
		if ambig, ok := errors.AsType[*authresolve.AmbiguousOwnerBindingError](matchErr); ok {
			level.Present = true
			level.Status = ExplainStatusError
			level.Detail = fmt.Sprintf("ambiguous: remotes match %s (%s)", strings.Join(ambig.Owners, ", "), strings.Join(ambig.Identities, ", "))
			return level, ambig.Error()
		}
		return level, ""
	}
	if chosen == nil {
		return level, ""
	}

	level.Present = true
	level.Identity = chosen.Identity
	level.ScopePath = chosen.Path
	level.ConfigFile = store.IdentityPath(chosen.Identity)
	status, account, warning := resolveBindingAccountState(store, authCfg, snap, *chosen)
	level.Account = account
	level.Status = status
	return level, warning
}

// detectMultiOwnerAttributionWarning checks whether two or more owner bindings
// matching fetch remotes in the current repository (across the target host and
// any cross-host remotes) contribute conflicting or partial Git commit
// attribution that is not already overridden by a higher-precedence repository
// or directory binding or local/worktree/command Git config.
func detectMultiOwnerAttributionWarning(
	ctx context.Context,
	gitClient *git.Client,
	snap StoreSnapshot,
	cwdCanon string,
	probe rawRepoRevParse,
	probed bool,
	gitProv ExplainGitProvenance,
) string {
	if !probed || !probe.inRepo {
		return ""
	}

	coveredByLiveOverride := func(entry *ExplainGitEntry) bool {
		return entry != nil && !entry.IsGH && isHighPrecedenceScope(entry.Scope)
	}
	fieldCoversName := coveredByLiveOverride(gitProv.UserName)
	fieldCoversEmail := coveredByLiveOverride(gitProv.UserEmail)

	if !probe.isBare && !probe.isModuleSubmodule {
		candidate := probe.mainWorktreeRoot
		for _, b := range snap.Bindings {
			matched := (b.Kind == ScopeRepository && pathsEqual(isWindowsPlatform, b.Path, probe.commonDir)) ||
				(b.Kind == ScopeDirectory && candidate != "" && pathIsWithin(isWindowsPlatform, candidate, b.Path))
			if !matched {
				continue
			}
			if _, failed := snap.IdentityErrs[b.Identity]; failed {
				continue
			}
			id := snap.Identities[b.Identity]
			if id.GitName != "" {
				fieldCoversName = true
			}
			if id.GitEmail != "" {
				fieldCoversEmail = true
			}
		}
	}
	if fieldCoversName && fieldCoversEmail {
		return ""
	}

	var attributedOwners []Binding
	for _, b := range snap.Bindings {
		if b.Kind != ScopeOwner {
			continue
		}
		if _, failed := snap.IdentityErrs[b.Identity]; failed {
			continue
		}
		id := snap.Identities[b.Identity]
		if id.GitName == "" && id.GitEmail == "" {
			continue
		}
		attributedOwners = append(attributedOwners, b)
	}
	if len(attributedOwners) < 2 {
		return ""
	}

	urls, err := readRepoFetchRemoteURLs(ctx, gitClient, cwdCanon)
	if err != nil || len(urls) == 0 {
		return ""
	}

	type attributedMatch struct {
		binding  Binding
		effName  string
		effEmail string
	}
	var contributing []attributedMatch
	for _, b := range sortBindings(isWindowsPlatform, attributedOwners) {
		id := snap.Identities[b.Identity]
		if !ownerBindingMatchesFetchURLs(b, id, urls) {
			continue
		}
		effName := id.GitName
		if fieldCoversName {
			effName = ""
		}
		effEmail := id.GitEmail
		if fieldCoversEmail {
			effEmail = ""
		}
		if effName == "" && effEmail == "" {
			continue
		}
		contributing = append(contributing, attributedMatch{
			binding:  b,
			effName:  effName,
			effEmail: effEmail,
		})
	}
	if len(contributing) < 2 {
		return ""
	}

	first := contributing[0]
	allEqual := true
	for _, c := range contributing[1:] {
		if c.effName != first.effName || c.effEmail != first.effEmail {
			allEqual = false
			break
		}
	}
	if allEqual {
		return ""
	}

	multiHost := false
	for _, c := range contributing[1:] {
		if !strings.EqualFold(c.binding.Host, first.binding.Host) {
			multiHost = true
			break
		}
	}
	labels := make([]string, 0, len(contributing))
	for _, c := range contributing {
		if multiHost {
			labels = append(labels, fmt.Sprintf("%s/%s (%s)", c.binding.Host, c.binding.Path, c.binding.Identity))
		} else {
			labels = append(labels, fmt.Sprintf("%s (%s)", c.binding.Path, c.binding.Identity))
		}
	}
	return fmt.Sprintf(
		"multiple owner bindings contribute Git commit attribution in this repository (%s); Git applies them in alphabetical order and may mix partial profiles; bind an identity that sets --git-name/--git-email with `gh auth use <identity>` (or update the bound identity with `gh auth identity edit`) to make commit attribution explicit",
		strings.Join(labels, ", "),
	)
}

// ownerBindingMatchesFetchURLs reports whether any fetch remote URL in urls
// triggers Git's `hasconfig:remote.*.url:` include for owner binding b
// (covering both HTTPS remotes and, when id.SSHHost is set, SSH remotes).
func ownerBindingMatchesFetchURLs(b Binding, id Identity, urls []string) bool {
	for _, rawURL := range urls {
		u, err := git.ParseURL(rawURL)
		if err != nil || !strings.EqualFold(u.Scheme, "https") {
			continue
		}
		if port := u.Port(); port != "" {
			if n, convErr := strconv.Atoi(port); convErr != nil || n != 443 {
				continue
			}
		}
		if !strings.EqualFold(u.Hostname(), b.Host) {
			continue
		}
		owner, ok := ExtractGitPathOwner(u.Path)
		if ok && strings.EqualFold(owner, b.Path) {
			return true
		}
	}
	if id.SSHHost != "" {
		if sshOwners, err := RepoSSHRemoteOwnersForURLs(urls, b.Host, id.SSHHost); err == nil {
			if slices.ContainsFunc(sshOwners, func(o string) bool { return strings.EqualFold(o, b.Path) }) {
				return true
			}
		}
	}
	return false
}

func evalActiveAccountLevel(authCfg gh.AuthConfig, host string) ExplainPrecedenceLevel {
	level := ExplainPrecedenceLevel{Level: ExplainLevelActiveAccount}
	activeUser := authresolve.ActiveUserForHost(authCfg, host)
	if activeUser != "" {
		level.Present = true
		level.Account = activeUser
		level.Status = ExplainStatusLoggedIn
		return level
	}
	// Legacy host-level oauth_token or unkeyed keyring tokens can authenticate
	// without a saved username.
	if _, ok := readStoredActiveTokenReadOnly(authCfg, host); ok {
		level.Present = true
		level.Status = ExplainStatusLoggedIn
		level.Detail = "stored token (username unknown)"
	}
	return level
}

// readStoredActiveTokenReadOnly reads a stored (non-environment) active
// credential for host without triggering OAuth token refresh.
func readStoredActiveTokenReadOnly(authCfg gh.AuthConfig, host string) (gh.Credential, bool) {
	// If an env token is set for host, ActiveToken would return the env token
	// instead of stored credentials; check keyring storage directly so env
	// vars never masquerade as a stored active token.
	if _, hasEnv := authCfg.EnvToken(host); hasEnv {
		if tok, err := authCfg.TokenFromKeyring(host); err == nil && tok != "" {
			return gh.Credential{Token: tok, Source: gh.TokenSourceKeyring}, true
		}
		return gh.Credential{}, false
	}

	cred := authCfg.ActiveToken(host)
	if cred.Token == "" {
		return gh.Credential{}, false
	}
	return cred, true
}

func resolveBindingAccountState(store *Store, authCfg gh.AuthConfig, snap StoreSnapshot, b Binding) (status, account, warning string) {
	src := authresolve.SourceBindingDirectory
	switch b.Kind {
	case ScopeRepository:
		src = authresolve.SourceBindingRepository
	case ScopeOwner:
		src = authresolve.SourceBindingOwner
	}
	unsetCmd := authresolve.FormatUnsetCommand(src, b.Path, b.Host)

	if _, failed := snap.IdentityErrs[b.Identity]; failed {
		return ExplainStatusMissingIdentity, "", fmt.Sprintf(
			"identity %q bound to this %s has an invalid or unreadable identity config (%s); run `%s`",
			b.Identity, src.ScopeLabel(), store.IdentityPath(b.Identity), unsetCmd,
		)
	}
	id := snap.Identities[b.Identity]
	if canonical, loggedIn := matchLoggedInUserOnHost(authCfg, b.Host, id.Account); loggedIn {
		return ExplainStatusLoggedIn, canonical, ""
	}
	return ExplainStatusLoggedOut, id.Account, (&authresolve.BoundAccountMissingError{
		Host:      b.Host,
		Account:   id.Account,
		Identity:  b.Identity,
		Source:    src,
		ScopePath: b.Path,
	}).Error()
}

// verifyEffectiveCredentialReadOnly checks the winning account's stored
// credential directly.
func verifyEffectiveCredentialReadOnly(authCfg gh.AuthConfig, host string, effective ExplainEffective) string {
	if effective.Status != ExplainStatusLoggedIn {
		return ""
	}
	now := time.Now()
	switch effective.Source {
	case ExplainLevelInvocationOverride, ExplainLevelRepositoryBinding, ExplainLevelDirectoryBinding, ExplainLevelOwnerBinding:
		if effective.Account != "" {
			if storedHost, matched, found := findSavedUserWithHost(authCfg, host, effective.Account); found {
				cred, err := authCfg.TokenForUser(storedHost, matched)
				if err != nil || cred.Token == "" {
					return fmt.Sprintf("stored token for %[1]s account %q could not be read; run `gh auth login --hostname %[1]s`", host, matched)
				}
				return checkCredentialExpiryWarning(host, matched, cred, now)
			}
		}
		return ""
	case ExplainLevelActiveAccount:
		if effective.Account != "" {
			if storedHost, matched, found := findSavedUserWithHost(authCfg, host, effective.Account); found {
				if cred, err := authCfg.TokenForUser(storedHost, matched); err == nil && cred.Token != "" {
					return checkCredentialExpiryWarning(host, matched, cred, now)
				}
			}
		}
		cred, ok := readStoredActiveTokenReadOnly(authCfg, host)
		if !ok {
			return fmt.Sprintf("stored token for %[1]s could not be read; run `gh auth login --hostname %[1]s`", host)
		}
		return checkCredentialExpiryWarning(host, effective.Account, cred, now)
	default:
		return ""
	}
}

// checkCredentialExpiryWarning distinguishes an already-expired credential
// (access token expired with no valid refresh token) from a refresh token that
// has expired while the current access token is still valid.
func checkCredentialExpiryWarning(host, account string, cred gh.Credential, now time.Time) string {
	accessExpired := cred.ExpiresAt != nil && !cred.ExpiresAt.After(now)
	refreshExpired := cred.IsRefreshable() && cred.RefreshTokenExpiresAt != nil && !cred.RefreshTokenExpiresAt.After(now)

	if accessExpired && (!cred.IsRefreshable() || refreshExpired) {
		return (&authresolve.ExpiredTokenError{Host: host, Account: account}).Error()
	}
	if refreshExpired {
		if account != "" {
			return fmt.Sprintf(
				"refresh token for %[1]s account %s has expired; the current access token is still valid, but future automatic renewal will require `gh auth login --hostname %[1]s`",
				host, account,
			)
		}
		return fmt.Sprintf(
			"refresh token for %[1]s has expired; the current access token is still valid, but future automatic renewal will require `gh auth login --hostname %[1]s`",
			host,
		)
	}
	return ""
}

type orderedExplainHelper struct {
	rawKey string
	entry  ExplainGitEntry
}

type liveGitProvenanceInput struct {
	cwdCanon        string
	host            string
	scope           ExplainScope
	hasBinding      bool
	bindingGoverns  bool
	ownerGoverns    bool
	ownerGlobalOnly bool
	boundOwner      string
	boundIdentity   string
	boundAccount    string
	boundStatus     string
	boundID         Identity
}

func inspectLiveGitProvenance(ctx context.Context, opts ExplainOptions, in liveGitProvenanceInput) (ExplainGitProvenance, []string, string, string) {
	store := opts.Store
	gitClient := opts.GitClient
	envLookup := opts.EnvLookup
	cwdCanon := in.cwdCanon
	host := in.host
	scope := in.scope
	hasBinding := in.hasBinding
	bindingGoverns := in.bindingGoverns
	ownerGoverns := in.ownerGoverns
	ownerGlobalOnly := in.ownerGlobalOnly
	boundOwner := in.boundOwner
	boundIdentity := in.boundIdentity
	boundID := in.boundID
	var prov ExplainGitProvenance
	var warnings []string
	var inheritedNameOrigin, inheritedEmailOrigin string

	if authPath, err := CanonicalizeFSPath(store.AuthConfigPath()); err == nil {
		prov.AuthConfigPath = authPath
	} else {
		prov.AuthConfigPath = store.AuthConfigPath()
	}

	if err := CheckGitVersion(ctx, gitClient); err != nil {
		prov.Available = false
		var exitErr *exec.ExitError
		var gitErr *git.GitError
		switch {
		case errors.Is(err, ErrUnsupportedGitVersion):
			prov.UnavailableReason = err.Error()
		case errors.As(err, &exitErr) || errors.As(err, &gitErr):
			prov.UnavailableReason = "git config could not be read; check your Git configuration"
		default:
			prov.UnavailableReason = "git executable is unavailable"
		}
		warnings = append(warnings, fmt.Sprintf("live Git config inspection unavailable: %s", prov.UnavailableReason))
		return prov, warnings, "", ""
	}

	var (
		entries []gitConfigListEntry
		err     error
	)
	if ownerGlobalOnly {
		entries, err = listEffectiveGitConfigGlobalOnly(ctx, gitClient)
	} else {
		entries, err = listEffectiveGitConfig(ctx, gitClient, cwdCanon)
	}
	if err != nil {
		prov.Available = false
		prov.UnavailableReason = "git config could not be read; check your Git configuration"
		warnings = append(warnings, fmt.Sprintf("live Git config inspection unavailable: %s", prov.UnavailableReason))
		return prov, warnings, "", ""
	}
	prov.Available = true

	authFileExists := false
	if info, statErr := os.Stat(store.AuthConfigPath()); statErr == nil && !info.IsDir() {
		authFileExists = true
	}

	// Inspect global auth.gitconfig inclusion, host-wide effective username
	// (declaration-order last-value-wins, with empty value clearing), scoped
	// Git attribution keys (user.*, author.*, committer.*), active host/wildcard
	// credential helpers, and path/user-scoped conditional helpers.
	var (
		effectiveUser          *ExplainGitEntry
		effectiveUseHTTPPath   *ExplainGitEntry
		effectiveSSHCmd        *ExplainGitEntry
		effectiveSSHVar        *ExplainGitEntry
		effectiveGitUserName   *ExplainGitEntry
		effectiveGitUserEmail  *ExplainGitEntry
		lastManagedUserName    *ExplainGitEntry
		lastManagedUserEmail   *ExplainGitEntry
		effectiveAuthorName    *ExplainGitEntry
		effectiveAuthorEmail   *ExplainGitEntry
		effectiveCommitterName *ExplainGitEntry
		effectiveCommitterMail *ExplainGitEntry
		hostHelpers            []ExplainGitEntry
		conditionalHelpers     []orderedExplainHelper
	)

	makeAttributionEntry := func(key string, e gitConfigListEntry) *ExplainGitEntry {
		val := e.value
		redacted := e.scope == "command"
		if redacted {
			val = ""
		}
		return &ExplainGitEntry{
			Scope:    e.scope,
			Origin:   e.origin,
			Key:      key,
			Value:    val,
			IsGH:     store.IsManagedOrigin(e.origin),
			Redacted: redacted,
		}
	}

	for _, e := range entries {
		if !prov.AuthConfigIncluded && authFileExists && e.scope == "global" && isAuthIncludeEntry(store, e) {
			prov.AuthConfigIncluded = true
			prov.AuthConfigIncludeOwner = e.origin
		}
		switch strings.ToLower(e.key) {
		case "user.name":
			entry := makeAttributionEntry("user.name", e)
			effectiveGitUserName = entry
			if entry.IsGH {
				lastManagedUserName = entry
			}
			continue
		case "user.email":
			entry := makeAttributionEntry("user.email", e)
			effectiveGitUserEmail = entry
			if entry.IsGH {
				lastManagedUserEmail = entry
			}
			continue
		case "author.name":
			effectiveAuthorName = makeAttributionEntry("author.name", e)
			continue
		case "author.email":
			effectiveAuthorEmail = makeAttributionEntry("author.email", e)
			continue
		case "committer.name":
			effectiveCommitterName = makeAttributionEntry("committer.name", e)
			continue
		case "committer.email":
			effectiveCommitterMail = makeAttributionEntry("committer.email", e)
			continue
		case "core.sshcommand":
			effectiveSSHCmd = &ExplainGitEntry{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    "core.sshCommand",
				Value:  formatSSHCommandDisplayFor(isWindowsPlatform, e.value),
				IsGH:   store.IsManagedOrigin(e.origin),
			}
			continue
		case "ssh.variant":
			effectiveSSHVar = &ExplainGitEntry{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    "ssh.variant",
				Value:  strings.TrimSpace(e.value),
				IsGH:   store.IsManagedOrigin(e.origin),
			}
			continue
		}
		m := matchCredentialKeyForHost(e.key, host)
		if m.kind == credMatchNone {
			continue
		}
		safeKey := SanitizeCredentialKey(e.key)
		if m.attr == "usehttppath" {
			// Git's urlmatch ignores schemeless wildcard credential patterns
			// (such as credential.*.ghe.com.useHttpPath).
			if m.kind == credMatchPath || (strings.Contains(e.key, "*") && !strings.Contains(e.key, "://")) {
				continue
			}
			effectiveUseHTTPPath = &ExplainGitEntry{
				Scope:  e.scope,
				Origin: e.origin,
				Key:    safeKey,
				Value:  e.value,
				IsGH:   store.IsManagedOrigin(e.origin),
			}
			continue
		}
		if m.attr == "username" {
			if m.kind == credMatchPath {
				continue
			}
			if strings.TrimSpace(e.value) == "" {
				effectiveUser = nil
			} else {
				entry := ExplainGitEntry{
					Scope:  e.scope,
					Origin: e.origin,
					Key:    safeKey,
					Value:  e.value,
					IsGH:   store.IsManagedOrigin(e.origin),
				}
				effectiveUser = &entry
			}
			continue
		}
		if m.attr == "helper" {
			if m.kind == credMatchPath {
				if strings.TrimSpace(e.value) == "" {
					conditionalHelpers = slices.DeleteFunc(conditionalHelpers, func(h orderedExplainHelper) bool {
						return h.rawKey == e.key
					})
				} else {
					conditionalHelpers = append(conditionalHelpers, orderedExplainHelper{
						rawKey: e.key,
						entry: ExplainGitEntry{
							Scope:  e.scope,
							Origin: e.origin,
							Key:    safeKey,
							Value:  sanitizedExplainHelperValue(isWindowsPlatform, e.value),
							IsGH:   isGHHelperValue(isWindowsPlatform, e.value),
						},
					})
				}
				continue
			}
			if strings.TrimSpace(e.value) == "" {
				hostHelpers = nil
				conditionalHelpers = nil
			} else {
				hostHelpers = append(hostHelpers, ExplainGitEntry{
					Scope:  e.scope,
					Origin: e.origin,
					Key:    safeKey,
					Value:  sanitizedExplainHelperValue(isWindowsPlatform, e.value),
					IsGH:   isGHHelperValue(isWindowsPlatform, e.value),
				})
			}
		}
	}

	prov.EffectiveUsername = effectiveUser
	if effectiveUseHTTPPath != nil && (effectiveUseHTTPPath.IsGH || strings.EqualFold(effectiveUseHTTPPath.Value, "true")) && hasBinding {
		prov.UseHTTPPath = effectiveUseHTTPPath
	}
	if effectiveSSHCmd != nil && (boundID.SSHHost != "" || effectiveSSHCmd.IsGH) {
		prov.SSHCommand = effectiveSSHCmd
		if effectiveSSHVar != nil {
			prov.SSHVariant = effectiveSSHVar
		}
	}
	prov.CredentialHelpers = hostHelpers
	if len(conditionalHelpers) > 0 {
		prov.ConditionalHelpers = make([]ExplainGitEntry, len(conditionalHelpers))
		for i, h := range conditionalHelpers {
			prov.ConditionalHelpers[i] = h.entry
		}
	}

	// Check auth.gitconfig inclusion whenever a bound identity sets attribution,
	// even in a bound directory outside a Git repository. Gate live Git
	// user.name/user.email provenance and override comparisons on repository
	// scope because Git's gitdir: includeIf directives only evaluate inside
	// a Git repository.
	hasBoundAttribution := hasBinding && (boundID.GitName != "" || boundID.GitEmail != "")
	if hasBoundAttribution && !prov.AuthConfigIncluded {
		warnings = append(warnings, fmt.Sprintf(
			"identity %q sets Git commit attribution, but `auth.gitconfig` is not included in global Git config",
			boundID.Name,
		))
	}

	if scope.InRepo && !ownerGlobalOnly {
		var boundIDPath, boundAttrPath string
		if hasBinding && boundID.Name != "" {
			boundIDPath = store.canonicalManagedPath(store.IdentityPath(boundID.Name))
			boundAttrPath = store.canonicalManagedPath(store.IdentityAttributionPath(boundID.Name))
		}
		isBoundIdentityOrigin := func(origin string) bool {
			if boundIDPath != "" && pathsEqual(isWindowsPlatform, origin, boundIDPath) {
				return true
			}
			if boundAttrPath != "" && pathsEqual(isWindowsPlatform, origin, boundAttrPath) {
				return true
			}
			return false
		}

		inspectAttributionField := func(
			fieldKey string,
			configuredValue string,
			effective *ExplainGitEntry,
			lastManaged *ExplainGitEntry,
			roleOverrides []*ExplainGitEntry,
			assign func(*ExplainGitEntry),
		) string {
			boundSetsField := hasBinding && configuredValue != ""
			hasManagedSource := lastManaged != nil
			if !boundSetsField && !hasManagedSource {
				return ""
			}

			assign(effective)

			var inheritedOrigin string
			if boundSetsField {
				otherManaged := effective != nil && effective.IsGH && !isBoundIdentityOrigin(effective.Origin)
				if otherManaged {
					// Identical cross-host attribution on the same scope resolves cleanly
					// without conflicting; keep the actual origin and emit no warning.
					if effective.Value != configuredValue {
						warnings = append(warnings, fmt.Sprintf(
							"Git %s from [%s] (%s) overrides identity %q Git attribution",
							fieldKey, effective.Scope, effective.Origin, boundID.Name,
						))
					}
				} else if prov.AuthConfigIncluded {
					if effective == nil {
						warnings = append(warnings, fmt.Sprintf(
							"Git %s is unset and overrides identity %q Git attribution",
							fieldKey, boundID.Name,
						))
					} else if !effective.IsGH {
						if effective.Scope != "command" && strings.TrimSpace(effective.Value) == "" {
							warnings = append(warnings, fmt.Sprintf(
								"Git %s is explicitly empty in [%s] (%s) and overrides identity %q Git attribution",
								fieldKey, effective.Scope, effective.Origin, boundID.Name,
							))
						} else {
							warnings = append(warnings, fmt.Sprintf(
								"Git %s from [%s] (%s) overrides identity %q Git attribution",
								fieldKey, effective.Scope, effective.Origin, boundID.Name,
							))
						}
					}
				}
			} else {
				inheritedOrigin = lastManaged.Origin
				if effective != nil && effective.IsGH {
					warnings = append(warnings, fmt.Sprintf(
						"Git %s is inherited from managed identity config (%s)",
						fieldKey, effective.Origin,
					))
				} else if effective != nil {
					if effective.Scope != "command" && strings.TrimSpace(effective.Value) == "" {
						warnings = append(warnings, fmt.Sprintf(
							"Git %s is explicitly empty in [%s] (%s) and overrides inherited managed identity config (%s)",
							fieldKey, effective.Scope, effective.Origin, inheritedOrigin,
						))
					} else {
						warnings = append(warnings, fmt.Sprintf(
							"Git %s from [%s] (%s) overrides inherited managed identity config (%s)",
							fieldKey, effective.Scope, effective.Origin, inheritedOrigin,
						))
					}
				}
			}

			for _, ov := range roleOverrides {
				if ov == nil {
					continue
				}
				if boundSetsField {
					warnings = append(warnings, fmt.Sprintf(
						"Git %s from [%s] (%s) overrides identity %q Git %s attribution",
						ov.Key, ov.Scope, ov.Origin, boundID.Name, fieldKey,
					))
				} else {
					warnings = append(warnings, fmt.Sprintf(
						"Git %s from [%s] (%s) overrides inherited managed identity config (%s) Git %s attribution",
						ov.Key, ov.Scope, ov.Origin, inheritedOrigin, fieldKey,
					))
				}
			}
			return inheritedOrigin
		}

		inheritedNameOrigin = inspectAttributionField(
			"user.name",
			boundID.GitName,
			effectiveGitUserName,
			lastManagedUserName,
			[]*ExplainGitEntry{effectiveAuthorName, effectiveCommitterName},
			func(e *ExplainGitEntry) { prov.UserName = e },
		)
		inheritedEmailOrigin = inspectAttributionField(
			"user.email",
			boundID.GitEmail,
			effectiveGitUserEmail,
			lastManagedUserEmail,
			[]*ExplainGitEntry{effectiveAuthorEmail, effectiveCommitterMail},
			func(e *ExplainGitEntry) { prov.UserEmail = e },
		)
	}

	// Collect live blocking conflicts when a persistent binding applies.
	if in.hasBinding {
		report := classifyCredentialEntries(isWindowsPlatform, store, host, in.boundAccount, entries)
		for _, b := range report.Blocking {
			val := b.Value
			if strings.HasSuffix(b.Key, ".helper") {
				val = sanitizedExplainHelperValue(isWindowsPlatform, b.Value)
			}
			prov.BlockingConflicts = append(prov.BlockingConflicts, ExplainGitConflict{
				Scope:  b.Scope,
				Origin: b.Origin,
				Key:    SanitizeCredentialKey(b.Key),
				Value:  val,
				Reason: b.Reason,
			})
		}

		// Flag HTTPS remotes embedding a conflicting URL username only when the
		// binding governs. For owner bindings, inspect any repo (including bare
		// repos and submodules) and filter strictly to HTTPS remotes matching
		// the bound owner on host.
		if !ownerGlobalOnly && in.bindingGoverns && (scope.Kind == string(ScopeRepository) || (ownerGoverns && scope.InRepo)) {
			ownerFilter := ""
			if ownerGoverns {
				ownerFilter = in.boundOwner
			}
			remoteConflicts, remoteWarnings := detectConflictingBoundHTTPSRemotes(ctx, gitClient, cwdCanon, host, ownerFilter, in.boundIdentity, in.boundAccount, in.boundStatus)
			prov.BlockingConflicts = append(prov.BlockingConflicts, remoteConflicts...)
			warnings = append(warnings, remoteWarnings...)
		}

		if len(report.Blocking) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"conflicting Git credential settings override `gh` for %s (%s found)",
				host, text.Pluralize(len(report.Blocking), "blocking conflict"),
			))
		}

		// Inspect scoped SSH configuration conflicts whenever this identity
		// opts into --ssh-host or inherits managed credentials/ssh/config.gitconfig.
		var (
			sshBlockingCount       int
			hasBlockingSSHEnvIssue bool
		)
		if hasBinding && boundID.SSHHost != "" && !prov.AuthConfigIncluded {
			warnings = append(warnings, fmt.Sprintf(
				"identity %q sets SSH host alias %q, but `auth.gitconfig` is not included in global Git config",
				boundID.Name, boundID.SSHHost,
			))
		}
		if boundID.SSHHost != "" || (prov.SSHCommand != nil && prov.SSHCommand.IsGH) {
			sshIssues := classifySSHConfigEntries(isWindowsPlatform, store, entries)
			sshBlockingCount = len(sshIssues)
			for _, issue := range sshIssues {
				prov.BlockingConflicts = append(prov.BlockingConflicts, ExplainGitConflict{
					Scope:  issue.Scope,
					Origin: issue.Origin,
					Key:    issue.Key,
					Value:  issue.Value,
					Reason: issue.Reason,
				})
			}
			if len(sshIssues) > 0 {
				warnings = append(warnings, fmt.Sprintf(
					"conflicting Git SSH settings override `gh auth git-ssh` (%s found)",
					text.Pluralize(len(sshIssues), "blocking conflict"),
				))
			}
			for _, envIssue := range classifySSHEnvIssues(isWindowsPlatform, envLookup) {
				hasBlockingSSHEnvIssue = true
				warnings = append(warnings, fmt.Sprintf(
					"%s (%s) is set in the environment: %s",
					envIssue.Key, envIssue.Value, envIssue.Reason,
				))
			}
		}

		// Detect SSH remotes for host inside any repository (including bare repos and submodules),
		// skipping unrelated cwd repositories when evaluating an explicit --owner globally.
		if scope.InRepo && !ownerGlobalOnly {
			if sshRemotes, sshErr := opts.DetectSSHRemotes(ctx, gitClient, cwdCanon, host); sshErr == nil && len(sshRemotes) > 0 {
				sshActive := prov.SSHCommand != nil && prov.SSHCommand.IsGH && sshBlockingCount == 0 && !hasBlockingSSHEnvIssue
				var (
					allNames         []string
					separateHostList []string
					inactiveNames    []string
				)
				sshRoutingGoverns := bindingGoverns && boundID.SSHHost != ""
				for _, r := range sshRemotes {
					safeURL := SanitizeRemoteURL(r.URL)
					label := fmt.Sprintf("%s (%s)", r.Name, safeURL)
					allNames = append(allNames, label)

					sameHost := strings.EqualFold(r.Host, host)
					ownerMatches := !ownerGoverns
					if ownerGoverns && sameHost {
						if isAllowedSSHRemotePort(r.URL) {
							if parsedURL, parseErr := git.ParseURL(r.URL); parseErr == nil {
								if ro, ok := ExtractGitPathOwner(parsedURL.Path); ok && strings.EqualFold(ro, boundOwner) {
									ownerMatches = true
								}
							}
						}
					}

					routedVia := ""
					if sshRoutingGoverns && sameHost && ownerMatches {
						if sshActive {
							routedVia = boundID.SSHHost
						} else {
							inactiveNames = append(inactiveNames, label)
						}
					} else if sshRoutingGoverns && !sameHost {
						separateHostList = append(separateHostList, label)
					}

					prov.SSHRemotes = append(prov.SSHRemotes, ExplainSSHRemote{
						Name:      r.Name,
						URL:       safeURL,
						Host:      r.Host,
						RoutedVia: routedVia,
					})
				}

				switch {
				case sshRoutingGoverns:
					if len(separateHostList) > 0 {
						warnings = append(warnings, fmt.Sprintf(
							"%s on a separate host (%s) will not be routed by `--ssh-host` for %s and will fail closed; switch gist remotes to HTTPS",
							text.Pluralize(len(separateHostList), "SSH remote"), strings.Join(separateHostList, ", "), host,
						))
					}
					if len(inactiveNames) > 0 && sshBlockingCount == 0 && !hasBlockingSSHEnvIssue && prov.AuthConfigIncluded {
						warnings = append(warnings, fmt.Sprintf(
							"%s detected for %s (%s), but managed `core.sshCommand` (`gh auth git-ssh`) is not active in this repository",
							text.Pluralize(len(inactiveNames), "SSH remote"), host, strings.Join(inactiveNames, ", "),
						))
					}
				case bindingGoverns && boundID.SSHHost == "":
					if prov.SSHCommand != nil && prov.SSHCommand.IsGH {
						warnings = append(warnings, fmt.Sprintf(
							"%s detected for %s (%s), but identity %[4]q has no `--ssh-host` alias; SSH operations will fail closed until you run `gh auth identity edit %[4]s --ssh-host <alias>`",
							text.Pluralize(len(sshRemotes), "SSH remote"), host, strings.Join(allNames, ", "), boundIdentity,
						))
					} else {
						warnings = append(warnings, fmt.Sprintf(
							"%s detected for %s (%s); identity %q has no `--ssh-host` alias (set `--ssh-host <alias>` or switch remotes to HTTPS)",
							text.Pluralize(len(sshRemotes), "SSH remote"), host, strings.Join(allNames, ", "), boundIdentity,
						))
					}
				default:
					warnings = append(warnings, fmt.Sprintf(
						"%s detected for %s (%s); Core HTTPS bindings do not route SSH remotes unless an identity configures `--ssh-host`",
						text.Pluralize(len(sshRemotes), "SSH remote"), host, strings.Join(allNames, ", "),
					))
				}
			}
		}
	} else if scope.InRepo && !ownerGlobalOnly {
		if sshRemotes, sshErr := opts.DetectSSHRemotes(ctx, gitClient, cwdCanon, host); sshErr == nil && len(sshRemotes) > 0 {
			names := make([]string, 0, len(sshRemotes))
			for _, r := range sshRemotes {
				safeURL := SanitizeRemoteURL(r.URL)
				prov.SSHRemotes = append(prov.SSHRemotes, ExplainSSHRemote{
					Name: r.Name,
					URL:  safeURL,
					Host: r.Host,
				})
				names = append(names, fmt.Sprintf("%s (%s)", r.Name, safeURL))
			}
			warnings = append(warnings, fmt.Sprintf(
				"%s detected for %s (%s); Core HTTPS bindings do not route SSH remotes unless an identity configures `--ssh-host`",
				text.Pluralize(len(sshRemotes), "SSH remote"), host, strings.Join(names, ", "),
			))
		}
	}

	return prov, warnings, inheritedNameOrigin, inheritedEmailOrigin
}

func detectConflictingBoundHTTPSRemotes(
	ctx context.Context,
	gitClient *git.Client,
	repoDir, host, ownerFilter, boundIdentity, boundAccount, boundStatus string,
) ([]ExplainGitConflict, []string) {
	remotes, err := readRepoRemotes(ctx, gitClient, repoDir)
	if err != nil {
		return nil, nil
	}
	gistHost, hasGist := GistCredentialHost(host)
	seen := map[string]bool{}
	var (
		conflicts []ExplainGitConflict
		warnings  []string
	)
	for _, r := range remotes {
		u, parseErr := git.ParseURL(r.url)
		if parseErr != nil || !strings.EqualFold(u.Scheme, "https") || u.User == nil {
			continue
		}
		if port := u.Port(); port != "" {
			if n, convErr := strconv.Atoi(port); convErr != nil || n != 443 {
				continue
			}
		}
		rh := strings.ToLower(u.Hostname())
		if ownerFilter != "" {
			if rh != host {
				continue
			}
			remoteOwner, hasOwner := ExtractGitPathOwner(u.Path)
			if !hasOwner || !strings.EqualFold(remoteOwner, ownerFilter) {
				continue
			}
		} else if rh != host && (!hasGist || rh != gistHost) {
			continue
		}
		embeddedUser := u.User.Username()
		if embeddedUser == "" || strings.EqualFold(embeddedUser, "x-access-token") {
			continue
		}
		if boundAccount != "" && strings.EqualFold(embeddedUser, boundAccount) {
			continue
		}
		safeURL := SanitizeRemoteURL(r.url)
		key := r.name + "\x00" + safeURL
		if seen[key] {
			continue
		}
		seen[key] = true
		conflicts = append(conflicts, ExplainGitConflict{
			Scope:  "local",
			Origin: "remote." + r.name,
			Key:    "remote." + r.name + ".url",
			Value:  safeURL,
			Reason: "remote URL username conflicts with bound identity",
		})
		warnings = append(warnings, fmt.Sprintf(
			"remote %q (%s) embeds a URL username that conflicts with bound identity %q (%s); Git credential lookup will fail closed",
			r.name, safeURL, boundIdentity, formatIdentityAccountSummary(boundAccount, boundStatus),
		))
	}
	return conflicts, warnings
}

func sanitizedExplainHelperValue(isWindows bool, raw string) string {
	if isGHHelperValue(isWindows, raw) {
		return "gh auth git-credential"
	}
	return FormatHelperDisplay(raw)
}

func formatIdentityAccountSummary(account, status string) string {
	if account != "" {
		return fmt.Sprintf("account %s", account)
	}
	if status != "" {
		return status
	}
	return "unknown account"
}

func findSavedUserWithHost(authCfg gh.AuthConfig, host, candidate string) (string, string, bool) {
	for _, key := range authresolve.MatchingHostKeys(authCfg, host) {
		users := slices.Clone(authCfg.UsersForHost(key))
		slices.Sort(users)
		if u, ok := authresolve.MatchLoggedInUser(users, candidate); ok {
			return key, u, true
		}
	}
	return "", "", false
}

func matchLoggedInUserOnHost(authCfg gh.AuthConfig, host, candidate string) (string, bool) {
	_, u, ok := findSavedUserWithHost(authCfg, host, candidate)
	return u, ok
}

func checkGitAttributionEnvOverrides(envLookup func(string) (string, bool), hasBinding bool, boundID Identity, inheritedNameOrigin, inheritedEmailOrigin string) []string {
	var warnings []string
	if (hasBinding && boundID.GitName != "") || inheritedNameOrigin != "" {
		targetDesc := fmt.Sprintf("identity %q", boundID.Name)
		if !hasBinding || boundID.GitName == "" {
			targetDesc = fmt.Sprintf("inherited managed identity config (%s)", inheritedNameOrigin)
		}
		if w := formatAttributionEnvWarning(envLookup, targetDesc, "user.name", "GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"); w != "" {
			warnings = append(warnings, w)
		}
	}
	if (hasBinding && boundID.GitEmail != "") || inheritedEmailOrigin != "" {
		targetDesc := fmt.Sprintf("identity %q", boundID.Name)
		if !hasBinding || boundID.GitEmail == "" {
			targetDesc = fmt.Sprintf("inherited managed identity config (%s)", inheritedEmailOrigin)
		}
		if w := formatAttributionEnvWarning(envLookup, targetDesc, "user.email", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"); w != "" {
			warnings = append(warnings, w)
		}
	}
	return warnings
}

func formatAttributionEnvWarning(envLookup func(string) (string, bool), targetDesc, setting string, keys ...string) string {
	var set []string
	for _, k := range keys {
		if _, ok := envLookup(k); ok {
			set = append(set, k)
		}
	}
	if len(set) == 0 {
		return ""
	}
	if len(set) == 1 {
		return fmt.Sprintf("%s is set in the environment and overrides %s Git %s attribution", set[0], targetDesc, setting)
	}
	return fmt.Sprintf("%s are set in the environment and override %s Git %s attribution", strings.Join(set, ", "), targetDesc, setting)
}
