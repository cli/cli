package featureflags_test

import (
	"testing"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	o "github.com/cli/cli/v2/pkg/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultRegistryIsEmpty(t *testing.T) {
	reg := featureflags.DefaultRegistry()
	require.NotNil(t, reg)
	assert.Empty(t, reg.Definitions())
	assert.Empty(t, reg.RemoteFlagNames())
	assert.False(t, reg.HasAnyAccountRemoteFlags())
}

func TestNewRegistryValidation(t *testing.T) {
	tests := []struct {
		name    string
		defs    []featureflags.Definition
		wantErr string
	}{
		{
			name:    "blank name",
			defs:    []featureflags.Definition{{Name: ""}},
			wantErr: "must be non-empty",
		},
		{
			name:    "whitespace-padded name",
			defs:    []featureflags.Definition{{Name: " flag_a "}},
			wantErr: "must be non-empty",
		},
		{
			name: "duplicate name",
			defs: []featureflags.Definition{
				{Name: "flag_a"},
				{Name: "flag_a"},
			},
			wantErr: "duplicate feature flag",
		},
		{
			name:    "unknown scope",
			defs:    []featureflags.Definition{{Name: "flag_a", Scope: featureflags.Scope(99)}},
			wantErr: "unknown scope",
		},
		{
			name:    "invalid env var with equals",
			defs:    []featureflags.Definition{{Name: "flag_a", EnvVar: "FOO=1"}},
			wantErr: "invalid env var",
		},
		{
			name:    "invalid config key with whitespace",
			defs:    []featureflags.Definition{{Name: "flag_a", ConfigKey: " key "}},
			wantErr: "invalid config key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := featureflags.NewRegistry(tt.defs...)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("sorts remote flag names and isolates copies", func(t *testing.T) {
		reg, err := featureflags.NewRegistry(
			featureflags.Definition{Name: "zeta", Remote: true},
			featureflags.Definition{Name: "local_only", Remote: false, EnvVar: "GH_LOCAL"},
			featureflags.Definition{Name: "alpha", Remote: true, Scope: featureflags.ScopeAnyAccount},
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha", "zeta"}, reg.RemoteFlagNames())
		assert.True(t, reg.HasAnyAccountRemoteFlags())

		names := reg.RemoteFlagNames()
		names[0] = "mutated"
		assert.Equal(t, []string{"alpha", "zeta"}, reg.RemoteFlagNames())
	})
}

func TestRegistryEvaluatePrecedenceAndScopes(t *testing.T) {
	acctA := featureflags.AccountKey{Host: "github.com", User: "alice"}
	acctB := featureflags.AccountKey{Host: "tenant.ghe.com", User: "bob"}

	mockConfigWithEntry := func(wantHost, wantKey string, entry o.Option[gh.ConfigEntry]) gh.Config {
		m := &ghmock.ConfigMock{}
		m.GetOrDefaultFunc = func(hostname, key string) o.Option[gh.ConfigEntry] {
			if hostname == wantHost && key == wantKey {
				return entry
			}
			return o.None[gh.ConfigEntry]()
		}
		return m
	}

	envMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	tests := []struct {
		name              string
		def               featureflags.Definition
		inputs            featureflags.EvalInputs
		wantEnabled       bool
		wantNeedsActive   bool
		wantNeedsAny      bool
		wantWarningSubstr string
	}{
		{
			name: "env true beats config false and remote false",
			def: featureflags.Definition{
				Name:      "feature_x",
				Remote:    true,
				EnvVar:    "GH_FEATURE_X",
				ConfigKey: "feature_x",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(map[string]string{"GH_FEATURE_X": "true"}),
				Config:        mockConfigWithEntry("github.com", "feature_x", o.Some(gh.ConfigEntry{Value: "disabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": false}},
			},
			wantEnabled:     true,
			wantNeedsActive: false,
		},
		{
			name: "explicit env false stops before config true and remote true",
			def: featureflags.Definition{
				Name:      "feature_x",
				Remote:    true,
				EnvVar:    "GH_FEATURE_X",
				ConfigKey: "feature_x",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(map[string]string{"GH_FEATURE_X": "0"}),
				Config:        mockConfigWithEntry("github.com", "feature_x", o.Some(gh.ConfigEntry{Value: "enabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": true}},
			},
			wantEnabled:     false,
			wantNeedsActive: false,
		},
		{
			name: "empty env falls through to user-provided config",
			def: featureflags.Definition{
				Name:      "feature_x",
				Remote:    true,
				EnvVar:    "GH_FEATURE_X",
				ConfigKey: "feature_x",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(map[string]string{"GH_FEATURE_X": "  "}),
				Config:        mockConfigWithEntry("github.com", "feature_x", o.Some(gh.ConfigEntry{Value: "enabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": false}},
			},
			wantEnabled:     true,
			wantNeedsActive: false,
		},
		{
			name: "invalid env value logs warning and falls through to remote",
			def: featureflags.Definition{
				Name:   "feature_x",
				Remote: true,
				EnvVar: "GH_FEATURE_X",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(map[string]string{"GH_FEATURE_X": "maybe"}),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": true}},
			},
			wantEnabled:       true,
			wantNeedsActive:   true,
			wantWarningSubstr: `ignoring invalid boolean value "maybe" for GH_FEATURE_X`,
		},
		{
			name: "config default value does not shadow remote true",
			def: featureflags.Definition{
				Name:      "feature_x",
				Remote:    true,
				ConfigKey: "feature_x",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				Config:        mockConfigWithEntry("github.com", "feature_x", o.Some(gh.ConfigEntry{Value: "disabled", Source: gh.ConfigDefaultProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": true}},
			},
			wantEnabled:     true,
			wantNeedsActive: true,
		},
		{
			name: "user-provided config false overrides remote true",
			def: featureflags.Definition{
				Name:      "feature_x",
				Remote:    true,
				ConfigKey: "feature_x",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				Config:        mockConfigWithEntry("github.com", "feature_x", o.Some(gh.ConfigEntry{Value: "disabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"feature_x": true}},
			},
			wantEnabled:     false,
			wantNeedsActive: false,
		},
		{
			name: "remote-only flag ignores local env and config controls",
			def: featureflags.Definition{
				Name:   "remote_only",
				Remote: true,
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(map[string]string{"GH_REMOTE_ONLY": "true"}),
				Config:        config.NewMockConfigFromString("remote_only: enabled\n"),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"remote_only": false}},
			},
			wantEnabled:     false,
			wantNeedsActive: true,
		},
		{
			name: "ScopeActiveAccount ignores non-active accounts",
			def: featureflags.Definition{
				Name:   "active_only",
				Scope:  featureflags.ScopeActiveAccount,
				Remote: true,
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				AnyAccounts:   []featureflags.AccountKey{acctA, acctB},
				RemoteFlags: map[featureflags.AccountKey]map[string]bool{
					acctA: {"active_only": false},
					acctB: {"active_only": true},
				},
			},
			wantEnabled:     false,
			wantNeedsActive: true,
		},
		{
			name: "ScopeAnyAccount enables when any eligible account has flag enabled",
			def: featureflags.Definition{
				Name:      "machine_wide",
				Scope:     featureflags.ScopeAnyAccount,
				Remote:    true,
				ConfigKey: "machine_wide",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				Config:        mockConfigWithEntry("github.com", "machine_wide", o.Some(gh.ConfigEntry{Value: "disabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				AnyAccounts:   []featureflags.AccountKey{acctA, acctB},
				RemoteFlags: map[featureflags.AccountKey]map[string]bool{
					acctA: {"machine_wide": false},
					acctB: {"machine_wide": true},
				},
			},
			wantEnabled:  true,
			wantNeedsAny: true,
		},
		{
			name: "ScopeAnyAccount honors global config override",
			def: featureflags.Definition{
				Name:      "machine_wide",
				Scope:     featureflags.ScopeAnyAccount,
				Remote:    true,
				ConfigKey: "machine_wide",
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				Config:        mockConfigWithEntry("", "machine_wide", o.Some(gh.ConfigEntry{Value: "disabled", Source: gh.ConfigUserProvided})),
				ActiveHost:    "github.com",
				ActiveAccount: &acctA,
				AnyAccounts:   []featureflags.AccountKey{acctA, acctB},
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctB: {"machine_wide": true}},
			},
			wantEnabled:  false,
			wantNeedsAny: false,
		},
		{
			name: "ScopeAnyAccount ignores cached flags for accounts no longer logged in",
			def: featureflags.Definition{
				Name:   "machine_wide",
				Scope:  featureflags.ScopeAnyAccount,
				Remote: true,
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:   envMap(nil),
				AnyAccounts: []featureflags.AccountKey{acctA},
				RemoteFlags: map[featureflags.AccountKey]map[string]bool{
					acctA: {"machine_wide": false},
					acctB: {"machine_wide": true},
				},
			},
			wantEnabled:  false,
			wantNeedsAny: true,
		},
		{
			name: "falls back to DefaultValue when no override or remote value exists",
			def: featureflags.Definition{
				Name:         "default_on",
				Remote:       true,
				DefaultValue: true,
			},
			inputs: featureflags.EvalInputs{
				LookupEnv: envMap(nil),
			},
			wantEnabled:     true,
			wantNeedsActive: true,
		},
		{
			name: "remote false overrides DefaultValue true",
			def: featureflags.Definition{
				Name:         "default_on",
				Remote:       true,
				DefaultValue: true,
			},
			inputs: featureflags.EvalInputs{
				LookupEnv:     envMap(nil),
				ActiveAccount: &acctA,
				RemoteFlags:   map[featureflags.AccountKey]map[string]bool{acctA: {"default_on": false}},
			},
			wantEnabled:     false,
			wantNeedsActive: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg, err := featureflags.NewRegistry(tt.def)
			require.NoError(t, err)

			snap, report := reg.Evaluate(tt.inputs)
			assert.Equal(t, tt.wantEnabled, snap.Enabled(tt.def.Name))
			assert.Equal(t, tt.wantNeedsActive, report.NeedsActiveRemote)
			assert.Equal(t, tt.wantNeedsAny, report.NeedsAnyRemote)
			if tt.wantWarningSubstr != "" {
				require.Len(t, report.Warnings, 1)
				assert.Contains(t, report.Warnings[0], tt.wantWarningSubstr)
			} else {
				assert.Empty(t, report.Warnings)
			}
		})
	}
}
