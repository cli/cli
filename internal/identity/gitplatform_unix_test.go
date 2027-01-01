//go:build !windows

package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeUnixPaths(t *testing.T) {
	assert.Equal(t, `/work\team/new`, normalizeGitPath(`/work\team/new`))
	assert.False(t, pathsEqual("/Work/Repo", "/work/repo"))
	assert.True(t, pathIsWithin("/work/team/app", "/work"))
	assert.False(t, pathIsWithin("/workspace/app", "/work"))
	assert.True(t, pathIsWithin("/any/path", "/"))
	assert.Equal(t, "gitdir:/work/**/.git", formatIncludeIfDirective("/work/**/.git"))
	require.ErrorContains(t, validateGitDirPath(`/work\team`), "backslashes")
}
