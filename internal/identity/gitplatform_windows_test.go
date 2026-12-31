package identity

import (
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeWindowsPaths(t *testing.T) {
	for input, expected := range map[string]string{
		`c:\Users\Alice\Work\`:    "C:/Users/Alice/Work",
		`C:\..`:                   "C:/",
		`C:\..\Windows`:           "C:/Windows",
		`\\server\share\..\other`: "//server/share/other",
		`\\.\pipe\x`:              "//./pipe/x",
		`\\?\C:\Users\a`:          "//?/C:/Users/a",
	} {
		assert.Equal(t, expected, normalizeGitPath(input), input)
	}
	assert.True(t, pathsEqual(`c:\Work\Repo`, `C:/work/repo/`))
	assert.True(t, pathIsWithin(`c:\WORK\App`, `C:/work`))
	assert.False(t, pathIsWithin(`\\server\other\x`, `\\server\share\..\other`))
	assert.True(t, pathIsWithin(`\\server\share\other\x`, `\\server\share\..\other`))
	assert.Equal(t, "gitdir/i:C:/Work/**/.git", formatIncludeIfDirective("C:/Work/**/.git"))
	require.NoError(t, validateGitDirPath(`C:\Users\Alice\work`))
	for _, path := range []string{`C:\Program Files\GitHub CLI\gh.exe`, `C:\Users\O'Brien\gh.exe`} {
		command := git.CredentialHelperCommand(path)
		assert.True(t, git.IsCredentialHelper(command), command)
	}
	assert.True(t, git.IsCredentialHelper(`!"C:\Program Files\GitHub CLI\GH.EXE" auth git-credential`))
}
