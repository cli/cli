package ghcmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeWindowsExecutablePath(t *testing.T) {
	for _, path := range []string{
		`C:\..`, `C:\work\link\..\gh.exe`, `\\server\share\a\..\bin\gh.exe`,
		`\\?\C:\Users\a\..\gh.exe`, `C:..\bin\gh.exe`,
	} {
		expected, err := filepath.Abs(path)
		require.NoError(t, err)
		assert.Equal(t, expected, normalizeExecutablePath(path))
	}
	for _, path := range []string{`\\..\gh.exe`, `\??\..\gh.exe`} {
		if filepath.VolumeName(path) == "" {
			assert.Equal(t, path, normalizeExecutablePath(path))
		}
	}
}
