package shared

import (
	"testing"

	"github.com/cli/cli/v2/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoggedInUsersForHostMergesCaseEquivalentHostKeys(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, "")
	_, err := cfg.Authentication().Login("Enterprise.Internal", "alice", "tok-alice", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("Enterprise.Internal", "BOB", "tok-bob-upper", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("enterprise.internal", "bob", "tok-bob", "https", false)
	require.NoError(t, err)
	_, err = cfg.Authentication().Login("enterprise.internal", "carol", "tok-carol", "https", false)
	require.NoError(t, err)
	require.NoError(t, cfg.Authentication().SwitchUser("enterprise.internal", "bob"))

	authCfg := cfg.Authentication()
	assert.Equal(t, []string{"enterprise.internal", "Enterprise.Internal"}, MatchingHostKeys(authCfg, "enterprise.internal"))
	assert.Equal(t, []string{"alice", "bob", "carol"}, LoggedInUsersForHost(authCfg, "enterprise.internal"))
	assert.True(t, IsAccountLoggedIn(authCfg, "enterprise.internal", "ALICE"))
	assert.True(t, IsAccountLoggedIn(authCfg, "enterprise.internal", "bob"))
	assert.False(t, IsAccountLoggedIn(authCfg, "enterprise.internal", "charlie"))
	assert.Equal(t, "bob", ActiveUserForHost(authCfg, "enterprise.internal"))
}
