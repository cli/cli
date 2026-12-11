package featureflags

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/gh"
)

// Scope controls which logged-in accounts contribute to remote evaluation of a flag.
type Scope int

const (
	// ScopeActiveAccount evaluates remote flag state only for the active account
	// on the default host. It is the default scope.
	ScopeActiveAccount Scope = iota
	// ScopeAnyAccount enables the flag when any eligible logged-in account on
	// the machine has the flag enabled remotely.
	ScopeAnyAccount
)

// AccountKey identifies a single logged-in GitHub account by normalized hostname
// and username.
type AccountKey struct {
	Host string
	User string
}

// Definition describes a registered client-side feature flag, its remote
// evaluation scope, and which local overrides it allows.
type Definition struct {
	// Name is the flag identifier passed to Snapshot.Enabled and sent to the
	// remote feature flag API when Remote is true.
	Name string
	// Scope selects active-account or any-account remote evaluation.
	Scope Scope
	// Remote reports whether this flag is fetched from the remote API.
	Remote bool
	// EnvVar is an optional environment variable override name. Leave empty to
	// disable environment overrides for this flag.
	EnvVar string
	// ConfigKey is an optional `gh config` key. Leave empty to disable config
	// overrides for this flag.
	ConfigKey string
	// DefaultValue is the fallback when no override or remote value applies.
	DefaultValue bool
}

// Registry holds a validated, immutable set of feature flag definitions.
type Registry struct {
	defs            []Definition
	remoteFlagNames []string
	hasAnyRemote    bool
}

var defaultRegistry = &Registry{}

// DefaultRegistry returns the registry of built-in `gh` client-side feature flags.
func DefaultRegistry() *Registry {
	return defaultRegistry
}

// NewRegistry validates and stores a set of feature flag definitions.
func NewRegistry(defs ...Definition) (*Registry, error) {
	seen := make(map[string]struct{}, len(defs))
	stored := make([]Definition, 0, len(defs))
	var remoteNames []string
	hasAnyRemote := false

	for _, def := range defs {
		if def.Name == "" || strings.TrimSpace(def.Name) != def.Name {
			return nil, fmt.Errorf("feature flag name %q must be non-empty without surrounding whitespace", def.Name)
		}
		if _, dup := seen[def.Name]; dup {
			return nil, fmt.Errorf("duplicate feature flag %q", def.Name)
		}
		if def.Scope != ScopeActiveAccount && def.Scope != ScopeAnyAccount {
			return nil, fmt.Errorf("feature flag %q has unknown scope %d", def.Name, def.Scope)
		}
		if def.EnvVar != "" && (strings.TrimSpace(def.EnvVar) != def.EnvVar || strings.ContainsRune(def.EnvVar, '=')) {
			return nil, fmt.Errorf("feature flag %q has invalid env var %q", def.Name, def.EnvVar)
		}
		if def.ConfigKey != "" && strings.TrimSpace(def.ConfigKey) != def.ConfigKey {
			return nil, fmt.Errorf("feature flag %q has invalid config key %q", def.Name, def.ConfigKey)
		}
		seen[def.Name] = struct{}{}
		stored = append(stored, def)
		if def.Remote {
			remoteNames = append(remoteNames, def.Name)
			if def.Scope == ScopeAnyAccount {
				hasAnyRemote = true
			}
		}
	}

	slices.Sort(remoteNames)

	return &Registry{
		defs:            stored,
		remoteFlagNames: remoteNames,
		hasAnyRemote:    hasAnyRemote,
	}, nil
}

// Definitions returns a copy of all registered flag definitions.
func (r *Registry) Definitions() []Definition {
	return slices.Clone(r.defs)
}

// RemoteFlagNames returns a sorted copy of registered flag names that use remote evaluation.
func (r *Registry) RemoteFlagNames() []string {
	return slices.Clone(r.remoteFlagNames)
}

// HasAnyAccountRemoteFlags reports whether any remote flag uses ScopeAnyAccount.
func (r *Registry) HasAnyAccountRemoteFlags() bool {
	return r.hasAnyRemote
}

// EvalInputs supplies the local inputs used to evaluate a Registry into a
// Snapshot without network calls or OS keyring access.
type EvalInputs struct {
	// LookupEnv reads an environment variable.
	LookupEnv func(key string) (string, bool)
	// Config provides optional `gh` configuration for user-set config overrides.
	Config gh.Config
	// ActiveHost is the normalized default host for ScopeActiveAccount config lookups.
	ActiveHost string
	// ActiveConfigHost is the exact raw default hostname (for example, from
	// GH_HOST or hosts.yml such as api.acme.ghe.com). When set,
	// ScopeActiveAccount config overrides check ActiveConfigHost, then
	// ActiveHost, and finally global config.
	ActiveConfigHost string
	// ActiveAccount is the eligible active account for ScopeActiveAccount remote lookups.
	ActiveAccount *AccountKey
	// AnyAccounts lists all eligible logged-in accounts for ScopeAnyAccount remote lookups.
	AnyAccounts []AccountKey
	// RemoteFlags maps each account to its cached remote flag values.
	RemoteFlags map[AccountKey]map[string]bool
}

// EvalReport summarizes non-fatal evaluation details for startup orchestration
// and `GH_DEBUG` diagnostics.
type EvalReport struct {
	// Warnings holds non-fatal notices (such as invalid override values) for `GH_DEBUG`.
	Warnings []string
	// NeedsActiveRemote is true when at least one ScopeActiveAccount remote flag
	// was not satisfied by a local env or config override.
	NeedsActiveRemote bool
	// NeedsAnyRemote is true when at least one ScopeAnyAccount remote flag was
	// not satisfied by a local env or config override.
	NeedsAnyRemote bool
}

// Evaluate computes an immutable Snapshot using precedence:
// env > config (gh.ConfigUserProvided only) > remote > DefaultValue.
// For ScopeActiveAccount, config overrides resolve in order: exact host
// (ActiveConfigHost), canonical host (ActiveHost), then global config.
// For ScopeAnyAccount, only global config overrides apply.
func (r *Registry) Evaluate(inputs EvalInputs) (Snapshot, EvalReport) {
	if len(r.defs) == 0 {
		return Snapshot{}, EvalReport{}
	}

	values := make(map[string]bool, len(r.defs))
	var report EvalReport

	for _, def := range r.defs {
		if def.EnvVar != "" {
			if raw, ok := inputs.LookupEnv(def.EnvVar); ok && strings.TrimSpace(raw) != "" {
				if val, valid := parseBoolOverride(raw); valid {
					values[def.Name] = val
					continue
				}
				report.Warnings = append(report.Warnings, fmt.Sprintf("ignoring invalid boolean value %q for %s", raw, def.EnvVar))
			}
		}

		if def.ConfigKey != "" && inputs.Config != nil {
			if raw, ok := lookupConfigOverride(inputs.Config, def.Scope, inputs.ActiveConfigHost, inputs.ActiveHost, def.ConfigKey); ok {
				if val, valid := parseBoolOverride(raw); valid {
					values[def.Name] = val
					continue
				}
				report.Warnings = append(report.Warnings, fmt.Sprintf("ignoring invalid boolean value %q for config key %s", raw, def.ConfigKey))
			}
		}

		if def.Remote {
			switch def.Scope {
			case ScopeActiveAccount:
				report.NeedsActiveRemote = true
				if inputs.ActiveAccount != nil {
					if acctFlags, ok := inputs.RemoteFlags[*inputs.ActiveAccount]; ok {
						if val, found := acctFlags[def.Name]; found {
							values[def.Name] = val
							continue
						}
					}
				}
			case ScopeAnyAccount:
				report.NeedsAnyRemote = true
				anyKnown := false
				anyEnabled := false
				for _, acct := range inputs.AnyAccounts {
					acctFlags, ok := inputs.RemoteFlags[acct]
					if !ok {
						continue
					}
					if val, found := acctFlags[def.Name]; found {
						anyKnown = true
						if val {
							anyEnabled = true
							break
						}
					}
				}
				if anyKnown {
					values[def.Name] = anyEnabled
					continue
				}
			}
		}

		values[def.Name] = def.DefaultValue
	}

	return Snapshot{values: values}, report
}

func lookupConfigOverride(cfg gh.Config, scope Scope, activeConfigHost, activeHost, key string) (string, bool) {
	if scope == ScopeActiveAccount {
		if val, ok := cfg.GetForHost(activeConfigHost, key).Value(); ok && strings.TrimSpace(val) != "" {
			return val, true
		}
		if activeHost != activeConfigHost {
			if val, ok := cfg.GetForHost(activeHost, key).Value(); ok && strings.TrimSpace(val) != "" {
				return val, true
			}
		}
	}

	entry, ok := cfg.GetOrDefault("", key).Value()
	if ok && entry.Source == gh.ConfigUserProvided && strings.TrimSpace(entry.Value) != "" {
		return entry.Value, true
	}
	return "", false
}

func parseBoolOverride(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on", "enabled":
		return true, true
	case "0", "false", "no", "off", "disabled":
		return false, true
	default:
		return false, false
	}
}
