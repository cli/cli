//go:build windows

package ghcmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareFeatureFlagWorkerEnvWindowsPaths(t *testing.T) {
	cwdDir := t.TempDir()
	t.Chdir(cwdDir)

	parentEnv := []string{
		`GH_CONFIG_DIR=\cfg`,
		`XDG_CACHE_HOME=rel-cache`,
		`USERPROFILE=rel-profile`,
		`AppData=rel-appdata`,
		`LocalAppData=rel-localappdata`,
	}

	got, err := prepareFeatureFlagWorkerEnv(parentEnv, "win-attempt-1")
	require.NoError(t, err)

	envMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := splitEnv(entry)
		require.True(t, ok)
		envMap[k] = v
	}

	// Drive-rooted \cfg must resolve via filepath.Abs to <volume>\cfg rather than <cwd>\cfg.
	wantRooted, err := filepath.Abs(`\cfg`)
	require.NoError(t, err)
	assert.Equal(t, wantRooted, envMap["GH_CONFIG_DIR"])

	for _, pair := range []struct {
		key string
		rel string
	}{
		{"XDG_CACHE_HOME", "rel-cache"},
		{"USERPROFILE", "rel-profile"},
		{"AppData", "rel-appdata"},
		{"LocalAppData", "rel-localappdata"},
	} {
		want, absErr := filepath.Abs(pair.rel)
		require.NoError(t, absErr)
		assert.Equal(t, want, envMap[pair.key])
	}
}
