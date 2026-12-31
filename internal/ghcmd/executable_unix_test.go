//go:build !windows

package ghcmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeUnixExecutablePath(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, dir := range []string{"target/sub/dir", "target/sub/bin", "work", "Cellar/gh/2/bin", "homebrew/bin", "homebrew/opt", "repos/repo"} {
		require.NoError(t, os.MkdirAll(filepath.Join(tmp, dir), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Cellar/gh/2/bin/gh"), []byte("fixture"), 0o700))
	link := filepath.Join(tmp, "work/link")
	require.NoError(t, os.Symlink(filepath.Join(tmp, "target/sub/dir"), link))
	assert.Equal(t, filepath.Join(tmp, "target/sub/bin/gh"), normalizeExecutablePath(link+"/../bin/gh"))
	binaryLink := filepath.Join(tmp, "homebrew/bin/gh")
	require.NoError(t, os.Symlink(filepath.Join(tmp, "Cellar/gh/2/bin/gh"), binaryLink))
	directoryLink := filepath.Join(tmp, "homebrew/opt/gh")
	require.NoError(t, os.Symlink(filepath.Join(tmp, "Cellar/gh/2"), directoryLink))
	assert.Equal(t, binaryLink, normalizeExecutablePath(binaryLink))
	assert.Equal(t, directoryLink+"/bin/gh", normalizeExecutablePath(directoryLink+"/bin/./gh"))
	t.Chdir(filepath.Join(tmp, "repos/repo"))
	t.Setenv("GH_PATH", "../../homebrew/opt/gh/bin/./gh")
	resolved := executablePath("gh")
	assert.Equal(t, directoryLink+"/bin/gh", resolved)
	t.Chdir(tmp)
	require.NoError(t, os.Remove(filepath.Join(tmp, "repos/repo")))
	assert.NotContains(t, resolved, "..")
	assert.NotContains(t, resolved, "Cellar")
	_, err = os.Stat(resolved)
	require.NoError(t, err)
}
