package extension

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateAvailable_IsLocal(t *testing.T) {
	e := &Extension{
		kind: LocalKind,
	}

	assert.False(t, e.UpdateAvailable())
}

func TestUpdateAvailable_NoCurrentVersion(t *testing.T) {
	e := &Extension{
		kind: LocalKind,
	}

	assert.False(t, e.UpdateAvailable())
}

func TestUpdateAvailable_NoLatestVersion(t *testing.T) {
	e := &Extension{
		kind:           BinaryKind,
		currentVersion: "1.0.0",
	}

	assert.False(t, e.UpdateAvailable())
}

func TestUpdateAvailable_CurrentVersionIsLatestVersion(t *testing.T) {
	e := &Extension{
		kind:           BinaryKind,
		currentVersion: "1.0.0",
		latestVersion:  "1.0.0",
	}

	assert.False(t, e.UpdateAvailable())
}

func TestUpdateAvailable(t *testing.T) {
	e := &Extension{
		kind:           BinaryKind,
		currentVersion: "1.0.0",
		latestVersion:  "1.1.0",
	}

	assert.True(t, e.UpdateAvailable())
}

func TestOwnerLocalExtension(t *testing.T) {
	tempDir := t.TempDir()
	extPath := filepath.Join(tempDir, "extensions", "gh-local", "gh-local")
	assert.NoError(t, stubLocalExtension(tempDir, extPath))
	e := &Extension{
		kind: LocalKind,
		path: extPath,
	}

	assert.Equal(t, "", e.Owner())
}

func TestOwnerBinaryExtension(t *testing.T) {
	tempDir := t.TempDir()
	extName := "gh-bin-ext"
	extDir := filepath.Join(tempDir, "extensions", extName)
	extPath := filepath.Join(extDir, extName)
	bm := binManifest{
		Owner: "owner",
		Name:  "gh-bin-ext",
		Host:  "example.com",
		Tag:   "v1.0.1",
	}
	assert.NoError(t, stubBinaryExtension(extDir, bm))
	e := &Extension{
		kind: BinaryKind,
		path: extPath,
	}

	assert.Equal(t, "owner", e.Owner())
}

func TestOwnerGitExtension(t *testing.T) {
	gc := &mockGitClient{}
	gc.On("Config", "remote.origin.url").Return("git@github.com:owner/repo.git", nil).Once()
	e := &Extension{
		kind:      GitKind,
		gitClient: gc,
	}

	assert.Equal(t, "owner", e.Owner())
}

func TestOwnerCached(t *testing.T) {
	e := &Extension{
		owner: "cli",
	}

	assert.Equal(t, "cli", e.Owner())
}

func TestIsPinnedBinaryExtensionUnpinned(t *testing.T) {
	tempDir := t.TempDir()
	extName := "gh-bin-ext"
	extDir := filepath.Join(tempDir, "extensions", extName)
	extPath := filepath.Join(extDir, extName)
	bm := binManifest{
		Name: "gh-bin-ext",
	}
	assert.NoError(t, stubBinaryExtension(extDir, bm))
	e := &Extension{
		kind: BinaryKind,
		path: extPath,
	}

	assert.False(t, e.IsPinned())
}

func TestIsPinnedBinaryExtensionPinned(t *testing.T) {
	tempDir := t.TempDir()
	extName := "gh-bin-ext"
	extDir := filepath.Join(tempDir, "extensions", extName)
	extPath := filepath.Join(extDir, extName)
	bm := binManifest{
		Name:     "gh-bin-ext",
		IsPinned: true,
	}
	assert.NoError(t, stubBinaryExtension(extDir, bm))
	e := &Extension{
		kind: BinaryKind,
		path: extPath,
	}

	assert.True(t, e.IsPinned())
}

func TestIsPinnedGitExtensionUnpinned(t *testing.T) {
	tempDir := t.TempDir()
	extPath := filepath.Join(tempDir, "extensions", "gh-local", "gh-local")
	assert.NoError(t, stubExtension(extPath))

	gc := &mockGitClient{}
	gc.On("CommandOutput", []string{"rev-parse", "HEAD"}).Return("abcd1234", nil)
	e := &Extension{
		kind:      GitKind,
		gitClient: gc,
		path:      extPath,
	}

	assert.False(t, e.IsPinned())
	gc.AssertExpectations(t)
}

func TestIsPinnedGitExtensionPinned(t *testing.T) {
	tempDir := t.TempDir()
	extPath := filepath.Join(tempDir, "extensions", "gh-local", "gh-local")
	assert.NoError(t, stubPinnedExtension(extPath, "abcd1234"))

	gc := &mockGitClient{}
	gc.On("CommandOutput", []string{"rev-parse", "HEAD"}).Return("abcd1234", nil)
	e := &Extension{
		kind:      GitKind,
		gitClient: gc,
		path:      extPath,
	}

	assert.True(t, e.IsPinned())
	gc.AssertExpectations(t)
}

func TestIsPinnedLocalExtension(t *testing.T) {
	tempDir := t.TempDir()
	extPath := filepath.Join(tempDir, "extensions", "gh-local", "gh-local")
	assert.NoError(t, stubLocalExtension(tempDir, extPath))
	e := &Extension{
		kind: LocalKind,
		path: extPath,
	}

	assert.False(t, e.IsPinned())
}

func TestLatestVersionGitExtensionUsesAuthenticatedCommand(t *testing.T) {
	t.Run("routes ls-remote through AuthenticatedCommandOutput", func(t *testing.T) {
		gc := &mockGitClient{}
		gc.On("AuthenticatedCommandOutput", []string{"ls-remote", "origin", "HEAD"}).
			Return("deadbeef\tHEAD\n", nil).Once()

		e := &Extension{
			kind:      GitKind,
			gitClient: gc,
		}
		assert.Equal(t, "deadbeef", e.LatestVersion())
		gc.AssertExpectations(t)
	})

	t.Run("propagates AuthEnv on ls-remote without invoking AuthEnv on local rev-parse", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell script git stub requires POSIX sh")
		}
		tmpDir := t.TempDir()
		logPath := filepath.Join(tmpDir, "git-ls-remote.log")
		fakeGit := filepath.Join(tmpDir, "git")
		script := `#!/bin/sh
case "$*" in
  *"config remote.origin.url"*)
    printf 'https://github.com/owner/gh-private.git\n'
    ;;
  *"rev-parse HEAD"*)
    printf '1111aaaa\n'
    ;;
  *"ls-remote origin HEAD"*)
    printf 'ENV=%s\nARGS=%s\n' "$GH_ACCOUNT" "$*" > "` + logPath + `"
    printf '2222bbbb\tHEAD\n'
    ;;
  *)
    exit 1
    ;;
esac
`
		require.NoError(t, os.WriteFile(fakeGit, []byte(script), 0o700))

		authEnvCalls := 0
		client := &git.Client{
			GhPath:  "/path/to/gh",
			GitPath: fakeGit,
			AuthEnv: func() (git.Authentication, error) {
				authEnvCalls++
				return git.Authentication{
					Env:     []string{"GH_ACCOUNT=bob"},
					Account: "bob",
				}, nil
			},
		}
		e := &Extension{
			kind:      GitKind,
			gitClient: &gitExecuter{client: client},
		}

		// Local rev-parse stays unauthenticated.
		assert.Equal(t, "1111aaaa", e.CurrentVersion())
		assert.Equal(t, 0, authEnvCalls)

		// Network ls-remote runs via AuthenticatedCommand with AuthEnv applied.
		assert.Equal(t, "2222bbbb", e.LatestVersion())
		assert.Equal(t, 1, authEnvCalls)

		logged, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Contains(t, string(logged), "ENV=bob\n")
		assert.Contains(t, string(logged), "credential.https://github.com.helper=")
		assert.Contains(t, string(logged), "credential.https://github.com.username=")
	})
}
