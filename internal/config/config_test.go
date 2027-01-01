package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cli/cli/v2/internal/gh"
	ghConfig "github.com/cli/go-gh/v2/pkg/config"
)

func newTestConfig() *cfg {
	return &cfg{
		cfg: ghConfig.ReadFromString(""),
	}
}

func TestNewConfigProvidesFallback(t *testing.T) {
	var spiedCfg *ghConfig.Config
	ghConfig.Read = func(fallback *ghConfig.Config) (*ghConfig.Config, error) {
		spiedCfg = fallback
		return fallback, nil
	}
	_, err := NewConfig()
	require.NoError(t, err)
	requireKeyWithValue(t, spiedCfg, []string{versionKey}, "1")
	requireKeyWithValue(t, spiedCfg, []string{gitProtocolKey}, "https")
	requireKeyWithValue(t, spiedCfg, []string{editorKey}, "")
	requireKeyWithValue(t, spiedCfg, []string{promptKey}, "enabled")
	requireKeyWithValue(t, spiedCfg, []string{pagerKey}, "")
	requireKeyWithValue(t, spiedCfg, []string{aliasesKey, "co"}, "pr checkout")
	requireKeyWithValue(t, spiedCfg, []string{httpUnixSocketKey}, "")
	requireKeyWithValue(t, spiedCfg, []string{browserKey}, "")
	requireKeyWithValue(t, spiedCfg, []string{clipboardKey}, "enabled")
	requireKeyWithValue(t, spiedCfg, []string{colorLabelsKey}, "disabled")
}

func TestGetOrDefaultApplicationDefaults(t *testing.T) {
	tests := []struct {
		key             string
		expectedDefault string
	}{
		{gitProtocolKey, "https"},
		{editorKey, ""},
		{promptKey, "enabled"},
		{pagerKey, ""},
		{httpUnixSocketKey, ""},
		{browserKey, ""},
		{clipboardKey, "enabled"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			// Given we have no top level configuration
			cfg := newTestConfig()

			// When we get a key that has no value, but has a default
			optionalEntry := cfg.GetOrDefault("", tt.key)

			// Then there is an entry with the default value, and source set as default
			entry := optionalEntry.Expect(fmt.Sprintf("expected there to be a value for %s", tt.key))
			require.Equal(t, tt.expectedDefault, entry.Value)
			require.Equal(t, gh.ConfigDefaultProvided, entry.Source)
		})
	}
}

func TestGetOrDefaultNonExistentKey(t *testing.T) {
	// Given we have no top level configuration
	cfg := newTestConfig()

	// When we get a key that has no value
	optionalEntry := cfg.GetOrDefault("", "non-existent-key")

	// Then it returns a None variant
	require.True(t, optionalEntry.IsNone(), "expected there to be no value")
}

func TestGetOrDefaultNonExistentHostSpecificKey(t *testing.T) {
	// Given have no top level configuration
	cfg := newTestConfig()

	// When we get a key for a host that has no value
	optionalEntry := cfg.GetOrDefault("non-existent-host", "non-existent-key")

	// Then it returns a None variant
	require.True(t, optionalEntry.IsNone(), "expected there to be no value")
}

func TestGetOrDefaultExistingTopLevelKey(t *testing.T) {
	// Given have a top level config entry
	cfg := newTestConfig()
	cfg.Set("", "top-level-key", "top-level-value")

	// When we get that key
	optionalEntry := cfg.GetOrDefault("non-existent-host", "top-level-key")

	// Then it returns a Some variant containing the correct value and a source of user
	entry := optionalEntry.Expect("expected there to be a value")
	require.Equal(t, "top-level-value", entry.Value)
	require.Equal(t, gh.ConfigUserProvided, entry.Source)
}

func TestGetOrDefaultExistingHostSpecificKey(t *testing.T) {
	// Given have a host specific config entry
	cfg := newTestConfig()
	cfg.Set("github.com", "host-specific-key", "host-specific-value")

	// When we get that key
	optionalEntry := cfg.GetOrDefault("github.com", "host-specific-key")

	// Then it returns a Some variant containing the correct value and a source of user
	entry := optionalEntry.Expect("expected there to be a value")
	require.Equal(t, "host-specific-value", entry.Value)
	require.Equal(t, gh.ConfigUserProvided, entry.Source)
}

func TestGetOrDefaultHostnameSpecificKeyFallsBackToTopLevel(t *testing.T) {
	// Given have a top level config entry
	cfg := newTestConfig()
	cfg.Set("", "key", "value")

	// When we get that key on a specific host
	optionalEntry := cfg.GetOrDefault("github.com", "key")

	// Then it returns a Some variant containing the correct value by falling back
	// to the top level config, with a source of user
	entry := optionalEntry.Expect("expected there to be a value")
	require.Equal(t, "value", entry.Value)
	require.Equal(t, gh.ConfigUserProvided, entry.Source)
}

func TestGetForHost(t *testing.T) {
	t.Run("returns value stored directly under hosts.<hostname>", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Set("github.com", "feature_x", "disabled")

		val, ok := cfg.GetForHost("github.com", "feature_x").Value()
		require.True(t, ok)
		require.Equal(t, "disabled", val)
	})

	t.Run("does not fall back to top-level config or application defaults", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Set("", "feature_x", "enabled")
		cfg.Set("", promptKey, "disabled")

		require.True(t, cfg.GetForHost("github.com", "feature_x").IsNone())
		require.True(t, cfg.GetForHost("github.com", promptKey).IsNone())
		require.True(t, cfg.GetForHost("github.com", gitProtocolKey).IsNone())
	})

	t.Run("returns none for empty hostname, unset empty key, or unknown host", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Set("", "feature_x", "enabled")
		cfg.Set("", "", "top-level-empty-key")
		cfg.Set("github.com", "feature_x", "disabled")

		require.True(t, cfg.GetForHost("", "feature_x").IsNone())
		require.True(t, cfg.GetForHost("github.com", "").IsNone())
		require.True(t, cfg.GetForHost("acme.ghe.com", "feature_x").IsNone())
		require.True(t, cfg.GetForHost("github.com", "missing_key").IsNone())
	})

	t.Run("round-trips explicitly set empty key on host without top-level fallback", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Set("", "", "top-level-empty-key")
		cfg.Set("github.com", "", "host-empty-key")

		val, ok := cfg.GetForHost("github.com", "").Value()
		require.True(t, ok)
		require.Equal(t, "host-empty-key", val)
		require.True(t, cfg.GetForHost("acme.ghe.com", "").IsNone())

		entry, ok := cfg.GetOrDefault("github.com", "").Value()
		require.True(t, ok)
		require.Equal(t, "host-empty-key", entry.Value)
		require.Equal(t, gh.ConfigUserProvided, entry.Source)
	})
}

func TestFallbackConfig(t *testing.T) {
	cfg := fallbackConfig()
	requireKeyWithValue(t, cfg, []string{gitProtocolKey}, "https")
	requireKeyWithValue(t, cfg, []string{editorKey}, "")
	requireKeyWithValue(t, cfg, []string{promptKey}, "enabled")
	requireKeyWithValue(t, cfg, []string{pagerKey}, "")
	requireKeyWithValue(t, cfg, []string{aliasesKey, "co"}, "pr checkout")
	requireKeyWithValue(t, cfg, []string{httpUnixSocketKey}, "")
	requireKeyWithValue(t, cfg, []string{browserKey}, "")
	requireKeyWithValue(t, cfg, []string{clipboardKey}, "enabled")
	requireKeyWithValue(t, cfg, []string{colorLabelsKey}, "disabled")
	requireNoKey(t, cfg, []string{"unknown"})
}

func TestSetTopLevelKey(t *testing.T) {
	c := newTestConfig()
	host := ""
	key := "top-level-key"
	val := "top-level-value"
	c.Set(host, key, val)
	requireKeyWithValue(t, c.cfg, []string{key}, val)
}

func TestSetHostSpecificKey(t *testing.T) {
	c := newTestConfig()
	host := "github.com"
	key := "host-level-key"
	val := "host-level-value"
	c.Set(host, key, val)
	requireKeyWithValue(t, c.cfg, []string{hostsKey, host, key}, val)
}

func TestSetUserSpecificKey(t *testing.T) {
	c := newTestConfig()
	host := "github.com"
	user := "test-user"
	c.cfg.Set([]string{hostsKey, host, userKey}, user)

	key := "host-level-key"
	val := "host-level-value"
	c.Set(host, key, val)
	requireKeyWithValue(t, c.cfg, []string{hostsKey, host, key}, val)
	requireKeyWithValue(t, c.cfg, []string{hostsKey, host, usersKey, user, key}, val)
}

func TestSetUserSpecificKeyNoUserPresent(t *testing.T) {
	c := newTestConfig()
	host := "github.com"
	key := "host-level-key"
	val := "host-level-value"
	c.Set(host, key, val)
	requireKeyWithValue(t, c.cfg, []string{hostsKey, host, key}, val)
	requireNoKey(t, c.cfg, []string{hostsKey, host, usersKey})
}

func TestTelemetry(t *testing.T) {
	t.Run("returns default when not configured", func(t *testing.T) {
		c := newTestConfig()

		entry := c.Telemetry()

		require.Equal(t, "enabled", entry.Value)
		require.Equal(t, gh.ConfigDefaultProvided, entry.Source)
	})

	t.Run("returns user configured value", func(t *testing.T) {
		c := newTestConfig()
		c.Set("", telemetryKey, "disabled")

		entry := c.Telemetry()

		require.Equal(t, "disabled", entry.Value)
		require.Equal(t, gh.ConfigUserProvided, entry.Source)
	})

	t.Run("returns log when configured", func(t *testing.T) {
		c := newTestConfig()
		c.Set("", telemetryKey, "log")

		entry := c.Telemetry()

		require.Equal(t, "log", entry.Value)
		require.Equal(t, gh.ConfigUserProvided, entry.Source)
	})
}

func TestClipboard(t *testing.T) {
	t.Run("returns default when not configured", func(t *testing.T) {
		c := newTestConfig()

		entry := c.Clipboard()

		require.Equal(t, "enabled", entry.Value)
		require.Equal(t, gh.ConfigDefaultProvided, entry.Source)
	})

	t.Run("returns user configured value", func(t *testing.T) {
		c := newTestConfig()
		c.Set("", clipboardKey, "disabled")

		entry := c.Clipboard()

		require.Equal(t, "disabled", entry.Value)
		require.Equal(t, gh.ConfigUserProvided, entry.Source)
	})
}
