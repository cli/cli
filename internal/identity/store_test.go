package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidationAndGistHost(t *testing.T) {
	t.Run("ValidateName", func(t *testing.T) {
		for _, valid := range []string{"work", "personal-1", "a_b.c", "0work", "WorkAccount"} {
			require.NoError(t, ValidateName(valid), "expected %q valid", valid)
		}
		for _, invalid := range []string{"", ".hidden", "-dash", "a/b", `a\b`, "a..b", "has space", "CON", "nul.txt", "COM1", "lpt9.cfg", "bad\nline"} {
			require.Error(t, ValidateName(invalid), "expected %q invalid", invalid)
		}
	})

	t.Run("NormalizeHost", func(t *testing.T) {
		got, err := NormalizeHost("GitHub.COM")
		require.NoError(t, err)
		assert.Equal(t, "github.com", got)

		got, err = NormalizeHost("garage.github.com")
		require.NoError(t, err)
		assert.Equal(t, "garage.github.com", got)

		for _, invalid := range []string{"", " ", "github.com/foo", "github.com:443", ".github.com", "a..b", "bad*host"} {
			_, err := NormalizeHost(invalid)
			require.Error(t, err, "expected %q invalid", invalid)
		}
	})

	t.Run("ValidateAccount", func(t *testing.T) {
		require.NoError(t, ValidateAccount("alice-work"))
		for _, invalid := range []string{"", " alice", "alice ", "bad user", "bad\nuser"} {
			require.Error(t, ValidateAccount(invalid))
		}
	})

	t.Run("GistCredentialHost", func(t *testing.T) {
		h, ok := GistCredentialHost("github.com")
		assert.True(t, ok)
		assert.Equal(t, "gist.github.com", h)

		h, ok = GistCredentialHost("acme.ghe.com")
		assert.True(t, ok)
		assert.Equal(t, "gist.acme.ghe.com", h)

		_, ok = GistCredentialHost("ghe.internal")
		assert.False(t, ok)

		_, ok = GistCredentialHost("garage.github.com")
		assert.False(t, ok)

		_, ok = GistCredentialHost("github.localhost")
		assert.False(t, ok)
	})
}

func TestPlatformFormattingUnixAndWindows(t *testing.T) {
	t.Run("includeIf directive", func(t *testing.T) {
		assert.Equal(t, "gitdir:/work/**/.git", formatIncludeIfDirective(false, "/work/**/.git"))
		assert.Equal(t, "gitdir/i:C:/Work/**/.git", formatIncludeIfDirective(true, "C:/Work/**/.git"))
	})

	t.Run("helper command quoting", func(t *testing.T) {
		assert.Equal(t, "!'/usr/local/bin/gh' auth git-credential", formatGitHelperCommand(false, "/usr/local/bin/gh"))
		assert.Equal(t, `!'/opt/o'\''connor/gh' auth git-credential`, formatGitHelperCommand(false, "/opt/o'connor/gh"))
		assert.Equal(t, "!'C:/Program Files/GitHub CLI/gh.exe' auth git-credential", formatGitHelperCommand(true, `C:\Program Files\GitHub CLI\gh.exe`))
		assert.Equal(t, `!'C:/Users/O'\''Brien/gh.exe' auth git-credential`, formatGitHelperCommand(true, `C:\Users\O'Brien\gh.exe`))
	})

	t.Run("path normalization and matching", func(t *testing.T) {
		assert.Equal(t, "C:/Users/Alice/Work", normalizeWindowsPath(`c:\Users\Alice\Work\`))
		assert.Equal(t, "C:/", normalizeWindowsPath(`c:\`))
		assert.Equal(t, "//server/share/work", normalizeWindowsPath(`\\server\share\work\`))

		assert.True(t, pathsEqual(true, `c:\Work\Repo`, `C:/work/repo/`))
		assert.False(t, pathsEqual(false, `/Work/Repo`, `/work/repo`))

		assert.True(t, pathIsWithin(false, "/work/team/app", "/work"))
		assert.False(t, pathIsWithin(false, "/workspace/app", "/work"))
		assert.True(t, pathIsWithin(true, `c:\WORK\App`, `C:/work`))
		assert.False(t, pathIsWithin(true, `C:/workspace/app`, `C:/work`))
		assert.True(t, pathIsWithin(false, "/any/path", "/"))
		assert.True(t, pathIsWithin(true, "C:/any/path", "C:/"))
	})

	t.Run("validateGitDirPath", func(t *testing.T) {
		require.NoError(t, validateGitDirPath(false, "/Users/alice/work"))
		require.Error(t, validateGitDirPath(false, `/Users/alice\work`))
		require.Error(t, validateGitDirPath(false, "/Users/alice/w*rk"))
		require.Error(t, validateGitDirPath(false, "/Users/alice/w?rk"))
		require.Error(t, validateGitDirPath(false, "/Users/alice/[work]"))
		require.Error(t, validateGitDirPath(false, "/Users/alice/bad\tdir"))
		require.Error(t, validateGitDirPath(false, "/Users/alice/bad\x01dir"))
		require.Error(t, validateGitDirPath(false, "/Users/alice/bad\x7fdir"))

		require.NoError(t, validateGitDirPath(true, `C:\Users\Alice\work`))
		require.Error(t, validateGitDirPath(true, `C:\Users\Alice\w*rk`))
		require.Error(t, validateGitDirPath(true, "C:/Users/Alice/bad\tdir"))
	})

	t.Run("subsection escaping only escapes backslash and quote", func(t *testing.T) {
		escaped := escapeGitConfigSubsection(`a\b"c`)
		assert.Equal(t, `"a\\b\"c"`, escaped)
		parsed, err := parseGitConfigSubsection(escaped)
		require.NoError(t, err)
		assert.Equal(t, `a\b"c`, parsed)

		// \t in a subsection must not be turned into a literal tab character.
		parsedLiteral, err := parseGitConfigSubsection(`"a\tb"`)
		require.NoError(t, err)
		assert.Equal(t, "atb", parsedLiteral)
	})

	t.Run("isGHHelperValue", func(t *testing.T) {
		assert.True(t, isGHHelperValue(false, "!'/usr/local/bin/gh' auth git-credential"))
		assert.True(t, isGHHelperValue(false, "!gh auth git-credential"))
		assert.True(t, isGHHelperValue(true, `!'C:/Program Files/GitHub CLI/gh.exe' auth git-credential`))
		assert.True(t, isGHHelperValue(true, `!"C:\Program Files\GitHub CLI\GH.EXE" auth git-credential`))
		assert.True(t, isGHHelperValue(true, `!'C:/Users/O'\''Brien/gh.exe' auth git-credential`))
		assert.False(t, isGHHelperValue(false, "!gh auth git-credential --help"))
		assert.False(t, isGHHelperValue(false, "!gh auth git-credential && evil"))
		assert.False(t, isGHHelperValue(false, "!gh auth git-credential;evil"))
		assert.False(t, isGHHelperValue(false, "!gh auth git-credential # note"))
		assert.False(t, isGHHelperValue(false, "!gh auth git-credential $(id)"))
		assert.False(t, isGHHelperValue(false, "osxkeychain"))
		assert.False(t, isGHHelperValue(true, "manager"))
		assert.False(t, isGHHelperValue(false, "!git-credential-store"))
	})

	t.Run("renderAuthConfig orders owner -> shallowest dir -> deepest dir -> repo and has no unscoped credentials", func(t *testing.T) {
		bindings := []Binding{
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "owner-id", Host: "github.com", Kind: ScopeOwner, Path: "acme"},
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
		}
		rendered := string(renderAuthConfig(
			false,
			bindings,
			func(host string) string { return "/cfg/credentials/" + host + ".gitconfig" },
			func(host string) string { return "/cfg/credentials/owners/" + host + ".gitconfig" },
			func(name string) string { return "/cfg/identities/" + name + ".gitconfig" },
			func(name string) string { return "/cfg/identities/attribution/" + name + ".gitconfig" },
			"",
			func(string) (Identity, bool) { return Identity{}, false },
		))
		assert.NotContains(t, rendered, "[credential")
		assert.NotContains(t, rendered, "[core]")
		assert.NotContains(t, rendered, "ssh.gitconfig")
		assert.NotContains(t, rendered, "--identity")
		hostGlob := asciiCaseInsensitiveGlob("github.com")
		assert.Contains(t, rendered, `[includeIf "hasconfig:remote.*.url:https://`+hostGlob+`/[aA][cC][mM][eE]/**"]`)
		assert.Contains(t, rendered, `[includeIf "hasconfig:remote.*.url:https://*@`+hostGlob+`/[aA][cC][mM][eE]/**"]`)
		assert.Contains(t, rendered, `[includeIf "hasconfig:remote.*.url:https://`+hostGlob+`:443/[aA][cC][mM][eE]/**"]`)
		assert.Contains(t, rendered, `[includeIf "hasconfig:remote.*.url:https://*@`+hostGlob+`:443/[aA][cC][mM][eE]/**"]`)
		assert.Contains(t, rendered, `path = "/cfg/credentials/owners/github.com.gitconfig"`)
		assert.Contains(t, rendered, `path = "/cfg/identities/attribution/owner-id.gitconfig"`)
		assert.NotContains(t, rendered, `path = "/cfg/identities/owner-id.gitconfig"`)
		assert.NotContains(t, rendered, "ssh://")
		assert.NotContains(t, rendered, "git@")

		idxOwner := indexOf(t, rendered, `owner = "acme"`)
		idxRoot := indexOf(t, rendered, `directory = "/work"`)
		idxDeep := indexOf(t, rendered, `directory = "/work/team"`)
		idxRepo := indexOf(t, rendered, `repository = "/work/team/app/.git"`)
		assert.Less(t, idxOwner, idxRoot)
		assert.Less(t, idxRoot, idxDeep)
		assert.Less(t, idxDeep, idxRepo)

		parsed, err := parseAuthConfigBindings(false, []byte(rendered))
		require.NoError(t, err)
		assert.Equal(t, []Binding{
			{Identity: "owner-id", Host: "github.com", Kind: ScopeOwner, Path: "acme"},
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
		}, parsed)
	})

	t.Run("renderCredentialConfig uses plain gh auth git-credential without useHttpPath", func(t *testing.T) {
		unixCred := string(renderCredentialConfig(false, "github.com", "/usr/local/bin/gh"))
		assert.Contains(t, unixCred, `[credential "https://github.com"]`)
		assert.Contains(t, unixCred, `[credential "https://gist.github.com"]`)
		assert.Contains(t, unixCred, "\thelper =\n")
		assert.Contains(t, unixCred, `helper = "!'/usr/local/bin/gh' auth git-credential"`)
		assert.NotContains(t, unixCred, "useHttpPath")

		ownerCred := string(renderOwnerCredentialConfig(false, "github.com", "/usr/local/bin/gh"))
		assert.Contains(t, ownerCred, `[credential "https://github.com"]`)
		assert.Contains(t, ownerCred, "\tusername =\n")
		assert.Contains(t, ownerCred, "\tuseHttpPath = true\n")
		assert.NotContains(t, ownerCred, "gist.github.com")
		assert.NotContains(t, unixCred, "--identity")

		ghesCred := string(renderCredentialConfig(true, "ghe.internal", `C:\Program Files\GitHub CLI\gh.exe`))
		assert.Contains(t, ghesCred, `[credential "https://ghe.internal"]`)
		assert.NotContains(t, ghesCred, "gist.ghe.internal")
		assert.Contains(t, ghesCred, `helper = "!'C:/Program Files/GitHub CLI/gh.exe' auth git-credential"`)
	})
}

func indexOf(t *testing.T, haystack, needle string) int {
	t.Helper()
	idx := -1
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			idx = i
			break
		}
	}
	require.NotEqual(t, -1, idx, "expected %q in:\n%s", needle, haystack)
	return idx
}

func newIsolatedTestStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	git.IsolateConfig(t)
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	s := NewStore(StoreOptions{
		ConfigDir:       cfgDir,
		GhPath:          "/usr/local/bin/gh",
		GitClient:       &git.Client{GhPath: "/usr/local/bin/gh"},
		GlobalGitConfig: globalGitCfg,
	})
	return s, tmp, globalGitCfg
}

func TestCanonicalizeFSPathPhysicalAndCase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires Unix symlink privileges")
	}
	tmp := t.TempDir()
	realA := filepath.Join(tmp, "a")
	realB := filepath.Join(realA, "b")
	bracketDir := filepath.Join(tmp, "app", "[slug]")
	require.NoError(t, os.MkdirAll(realB, 0o755))
	require.NoError(t, os.MkdirAll(bracketDir, 0o755))

	linkPath := filepath.Join(tmp, "link")
	require.NoError(t, os.Symlink(realB, linkPath))

	// link/.. must resolve physically to <a>.
	gotParent, err := CanonicalizeFSPath(linkPath + string(filepath.Separator) + "..")
	require.NoError(t, err)
	wantA, err := CanonicalizeFSPath(realA)
	require.NoError(t, err)
	assert.Equal(t, wantA, gotParent)

	// Valid filesystem directories containing brackets succeed in CanonicalizeFSPath
	// but are rejected by CanonicalizeScopePath.
	gotBracket, err := CanonicalizeFSPath(bracketDir)
	require.NoError(t, err)
	assert.Contains(t, gotBracket, "[slug]")
	_, err = CanonicalizeScopePath(bracketDir)
	require.ErrorContains(t, err, "unsupported by Git includeIf")

	// Missing Unix paths preserve literal backslashes.
	missingBackslash := filepath.Join(tmp, `work\team`, "newconfig")
	gotMissing, err := CanonicalizeFSPath(missingBackslash)
	require.NoError(t, err)
	assert.Contains(t, gotMissing, `/work\team/newconfig`)

	// On macOS, on-disk casing is resolved so "work" matches on-disk "Work".
	if runtime.GOOS == "darwin" {
		mixedDir := filepath.Join(tmp, "WorkCase")
		require.NoError(t, os.MkdirAll(mixedDir, 0o755))
		lowerQuery := filepath.Join(tmp, "workcase")
		if _, statErr := os.Stat(lowerQuery); statErr == nil {
			gotMixed, err := CanonicalizeFSPath(lowerQuery)
			require.NoError(t, err)
			assert.Equal(t, "WorkCase", filepath.Base(gotMixed))
		}
	}
}

func TestNormalizeGhPath(t *testing.T) {
	t.Run("defaults empty and preserves dot-free, unresolvable, and Unix literal backslash/drive paths", func(t *testing.T) {
		assert.Equal(t, "gh", normalizeGhPath(""))
		assert.Equal(t, "/opt/homebrew/bin/gh", normalizeGhPath("/opt/homebrew/bin/gh"))
		assert.Equal(t, `C:\Program Files\GitHub CLI\gh.exe`, normalizeGhPath(`C:\Program Files\GitHub CLI\gh.exe`))
		assert.Equal(t, "/tmp/foo..bar/gh", normalizeGhPath("/tmp/foo..bar/gh"))

		if runtime.GOOS != "windows" {
			missingWithDots := filepath.Join(t.TempDir(), "no-such-dir") + "/../bin/gh"
			assert.Equal(t, missingWithDots, normalizeGhPath(missingWithDots))

			// On Unix, '\' is a valid filename character and "C:" is not a drive prefix.
			assert.Equal(t, `/tmp/a\..\b/gh`, normalizeGhPath(`/tmp/a\..\b/gh`))
			assert.Equal(t, `/tmp/C:../gh`, normalizeGhPath(`/tmp/C:../gh`))
			assert.Equal(t, `C:../gh`, normalizeGhPath(`C:../gh`))
			assert.Equal(t, `C:.\gh`, normalizeGhPath(`C:.\gh`))
		}
	})

	t.Run("Windows normalization uses lexical abs and leaves malformed UNC/device paths untouched", func(t *testing.T) {
		winVol := func(p string) string {
			if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
				return p[:2]
			}
			// Valid UNC \\server\share (only when neither server nor share is "..").
			if len(p) >= 2 && isWindowsPathSep(p[0]) && isWindowsPathSep(p[1]) {
				rest := p[2:]
				sepIdx := func(s string) int {
					for i := 0; i < len(s); i++ {
						if isWindowsPathSep(s[i]) {
							return i
						}
					}
					return -1
				}
				i1 := sepIdx(rest)
				if i1 <= 0 {
					return ""
				}
				host := rest[:i1]
				if host == "." || host == "?" || host == ".." {
					return ""
				}
				afterHost := rest[i1+1:]
				i2 := sepIdx(afterHost)
				share := afterHost
				if i2 >= 0 {
					share = afterHost[:i2]
				}
				if share == "" || share == ".." {
					return ""
				}
				return p[:2+i1+1+len(share)]
			}
			return ""
		}
		winSplit := func(p string) (string, string) {
			vol := winVol(p)
			for i := len(p) - 1; i >= len(vol); i-- {
				if isWindowsPathSep(p[i]) {
					return p[:i+1], p[i+1:]
				}
			}
			return vol, p[len(vol):]
		}
		winJoin := func(elems ...string) string {
			out := ""
			for _, e := range elems {
				if out == "" {
					out = e
				} else if isWindowsPathSep(out[len(out)-1]) {
					out += e
				} else {
					out += `\` + e
				}
			}
			return out
		}

		// Malformed UNC and device paths must never reach abs or get mutated.
		for _, malformed := range []string{
			`\\..\gh.exe`,
			`//../gh.exe`,
			`\/..\gh.exe`,
			`/\..\gh.exe`,
			`\\.\..\gh.exe`,
			`\??\..\gh.exe`,
		} {
			absCalled := false
			got := normalizeWindowsGhPathWith(malformed, winVol, winSplit, func(string) (string, error) {
				absCalled = true
				return `C:\wrong`, nil
			}, winJoin)
			assert.Equal(t, malformed, got, "malformed path %q must remain unchanged", malformed)
			assert.False(t, absCalled, "abs must not be called for malformed path %q", malformed)
		}

		// Dot-free Windows path skips abs completely.
		absCalled := false
		assert.Equal(t, `C:\Program Files\GitHub CLI\gh.exe`,
			normalizeWindowsGhPathWith(`C:\Program Files\GitHub CLI\gh.exe`, winVol, winSplit, func(string) (string, error) {
				absCalled = true
				return "", nil
			}, winJoin))
		assert.False(t, absCalled)

		// Valid Windows path with ".." resolves lexically via abs without dereferencing symlinks.
		var gotAbsInput string
		gotLexical := normalizeWindowsGhPathWith(`C:\work\link\..\gh.exe`, winVol, winSplit, func(d string) (string, error) {
			gotAbsInput = d
			return `C:\work`, nil
		}, winJoin)
		assert.Equal(t, `C:\work\link\..\`, gotAbsInput)
		assert.Equal(t, `C:\work\gh.exe`, gotLexical)

		// Valid UNC path with ".." resolves via abs.
		gotUNC := normalizeWindowsGhPathWith(`\\server\share\a\..\bin\gh.exe`, winVol, winSplit, func(d string) (string, error) {
			return `\\server\share\bin`, nil
		}, winJoin)
		assert.Equal(t, `\\server\share\bin\gh.exe`, gotUNC)

		// Valid drive-relative path with ".." delegates to abs.
		gotDriveRel := normalizeWindowsGhPathWith(`C:..\bin\gh.exe`, winVol, winSplit, func(d string) (string, error) {
			assert.Equal(t, `C:..\bin\`, d)
			return `C:\tools\bin`, nil
		}, winJoin)
		assert.Equal(t, `C:\tools\bin\gh.exe`, gotDriveRel)
	})

	t.Run("removes dot-dot segments from rendered credentials config so deleting origin repo keeps helper valid", func(t *testing.T) {
		git.IsolateConfig(t)
		tmp := t.TempDir()
		var resolvedTmp string
		var err error
		if isWindowsPlatform {
			resolvedTmp, err = filepath.Abs(tmp)
		} else {
			resolvedTmp, err = filepath.EvalSymlinks(tmp)
		}
		require.NoError(t, err)

		repoA := filepath.Join(tmp, "repos", "repo-a")
		binDir := filepath.Join(tmp, "gh-multi-account", "bin")
		require.NoError(t, os.MkdirAll(repoA, 0o755))
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		ghBin := filepath.Join(binDir, "gh")
		require.NoError(t, os.WriteFile(ghBin, []byte("#!/bin/sh\n"), 0o755))

		sep := string(filepath.Separator)
		relDotDotGh := repoA + sep + ".." + sep + ".." + sep + "gh-multi-account" + sep + "bin" + sep + "gh"

		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		store := NewStore(StoreOptions{
			ConfigDir:       cfgDir,
			GhPath:          relDotDotGh,
			GitClient:       &git.Client{GhPath: relDotDotGh},
			GlobalGitConfig: globalGitCfg,
		})
		store.globalIncludeUpdater = func(context.Context, string, bool) error { return nil }

		wantGh := filepath.Join(resolvedTmp, "gh-multi-account", "bin", "gh")
		assert.Equal(t, wantGh, store.ghPath)

		_, err = store.CreateIdentityAndBind(context.Background(),
			Identity{Name: "work", Host: "github.com", Account: "alice-work"},
			Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: repoA},
		)
		require.NoError(t, err)

		credBytes, err := os.ReadFile(store.CredentialPath("github.com"))
		require.NoError(t, err)
		credText := string(credBytes)
		assert.NotContains(t, credText, "..")
		assert.Contains(t, credText, filepath.ToSlash(wantGh))

		// Deleting repo-a must leave the normalized helper path valid on disk.
		require.NoError(t, os.RemoveAll(repoA))
		_, err = os.Stat(store.ghPath)
		require.NoError(t, err)
	})

	t.Run("preserves symlink semantics before dot-dot, after dot-dot, on dot-only paths, and on the gh binary itself", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix symlink privileges")
		}
		tmp := t.TempDir()
		resolvedTmp, err := filepath.EvalSymlinks(tmp)
		require.NoError(t, err)

		// 1. Symlink before "..": /work/link/../bin/gh where link -> /opt/tools/sub/dir
		//    must resolve to /opt/tools/sub/bin/gh, NOT /work/bin/gh.
		targetDir := filepath.Join(tmp, "opt", "tools", "sub", "dir")
		realBinDir := filepath.Join(tmp, "opt", "tools", "sub", "bin")
		decoyBinDir := filepath.Join(tmp, "work", "bin")
		require.NoError(t, os.MkdirAll(targetDir, 0o755))
		require.NoError(t, os.MkdirAll(realBinDir, 0o755))
		require.NoError(t, os.MkdirAll(decoyBinDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(realBinDir, "gh"), []byte("real"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(decoyBinDir, "gh"), []byte("decoy"), 0o755))

		workLink := filepath.Join(tmp, "work", "link")
		require.NoError(t, os.Symlink(targetDir, workLink))

		viaSymlinkDotDot := workLink + "/../bin/gh"
		gotViaSymlink := normalizeGhPath(viaSymlinkDotDot)
		assert.Equal(t, filepath.Join(resolvedTmp, "opt", "tools", "sub", "bin", "gh"), gotViaSymlink)
		assert.NotContains(t, gotViaSymlink, filepath.Join("work", "bin"))

		// 2. Symlink on the gh binary itself with no ".." stays completely untouched.
		homebrewBinDir := filepath.Join(tmp, "homebrew", "bin")
		cellarBinDir := filepath.Join(tmp, "Cellar", "gh", "2.0", "bin")
		require.NoError(t, os.MkdirAll(homebrewBinDir, 0o755))
		require.NoError(t, os.MkdirAll(cellarBinDir, 0o755))
		cellarGh := filepath.Join(cellarBinDir, "gh")
		require.NoError(t, os.WriteFile(cellarGh, []byte("cellar"), 0o755))
		homebrewGh := filepath.Join(homebrewBinDir, "gh")
		require.NoError(t, os.Symlink(cellarGh, homebrewGh))

		assert.Equal(t, homebrewGh, normalizeGhPath(homebrewGh))

		// 3. Upgrade-stable directory symlink: homebrew/opt/gh -> Cellar/gh/2.0.
		homebrewOptDir := filepath.Join(tmp, "homebrew", "opt")
		require.NoError(t, os.MkdirAll(homebrewOptDir, 0o755))
		optGhLink := filepath.Join(homebrewOptDir, "gh")
		require.NoError(t, os.Symlink(filepath.Join(tmp, "Cellar", "gh", "2.0"), optGhLink))

		// 3a. Directory symlink preserved on "."-only path (no EvalSymlinks).
		dotOnlyOptGh := optGhLink + "/bin/./gh"
		gotDotOnly := normalizeGhPath(dotOnlyOptGh)
		assert.Equal(t, filepath.Join(optGhLink, "bin", "gh"), gotDotOnly)
		assert.NotContains(t, gotDotOnly, "Cellar")
		assert.NotContains(t, gotDotOnly, "/./")

		// 3b. Directory symlink AFTER ".." preserved (EvalSymlinks runs only through last "..").
		repoA := filepath.Join(tmp, "repos", "repo-a")
		require.NoError(t, os.MkdirAll(repoA, 0o755))
		viaDotDotToOptGh := repoA + "/../../homebrew/opt/gh/bin/gh"
		gotOptGh := normalizeGhPath(viaDotDotToOptGh)
		assert.Equal(t, filepath.Join(resolvedTmp, "homebrew", "opt", "gh", "bin", "gh"), gotOptGh)
		assert.NotContains(t, gotOptGh, "Cellar")
		assert.NotContains(t, gotOptGh, "..")

		// 4. Symlink on the gh binary reached via ".." keeps .../homebrew/bin/gh (not Cellar).
		viaDotDotToSymlinkBin := repoA + "/../../homebrew/bin/gh"
		gotSymlinkBin := normalizeGhPath(viaDotDotToSymlinkBin)
		assert.Equal(t, filepath.Join(resolvedTmp, "homebrew", "bin", "gh"), gotSymlinkBin)
		assert.NotContains(t, gotSymlinkBin, "Cellar")
		assert.NotContains(t, gotSymlinkBin, "..")

		// 5. Relative path with ".." resolves physically through last ".." while keeping
		//    directory and binary symlinks after it.
		t.Chdir(repoA)
		gotRelative := normalizeGhPath("../../homebrew/opt/gh/bin/./gh")
		assert.Equal(t, filepath.Join(resolvedTmp, "homebrew", "opt", "gh", "bin", "gh"), gotRelative)
		assert.NotContains(t, gotRelative, "Cellar")
		assert.NotContains(t, gotRelative, "..")
	})
}

func TestStoreIdentityAndBindingLifecycle(t *testing.T) {
	ctx := context.Background()
	store, tmp, globalGitCfg := newIsolatedTestStore(t)

	// 1. CreateIdentity writes identities/work.gitconfig with 0600 and does not touch global gitconfig.
	created, err := store.CreateIdentity(ctx, Identity{Name: "work", Host: "GitHub.com", Account: "alice-work"})
	require.NoError(t, err)
	assert.Equal(t, Identity{Name: "work", Host: "github.com", Account: "alice-work"}, created)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(store.IdentityPath("work"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	_, err = os.Stat(globalGitCfg)
	require.ErrorIs(t, err, os.ErrNotExist, "CreateIdentity must not touch global Git config")

	// Lock file is anchored inside the canonical store directory.
	_, err = os.Stat(filepath.Join(store.ConfigDir(), lockFileName))
	require.NoError(t, err)

	// 2. Duplicate identity creation fails closed (case-insensitively).
	_, err = store.CreateIdentity(ctx, Identity{Name: "Work", Host: "github.com", Account: "bob"})
	require.ErrorIs(t, err, ErrIdentityExists)

	// 3. Create second identity for GHES.
	_, err = store.CreateIdentity(ctx, Identity{Name: "corp", Host: "ghe.internal", Account: "alice-corp"})
	require.NoError(t, err)

	ids, err := store.ListIdentities()
	require.NoError(t, err)
	assert.Equal(t, []Identity{
		{Name: "corp", Host: "ghe.internal", Account: "alice-corp"},
		{Name: "work", Host: "github.com", Account: "alice-work"},
	}, ids)

	// 4. Bind directory and verify files + global include.
	workDir := filepath.Join(tmp, "work-dir")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir}))

	if runtime.GOOS != "windows" {
		for _, p := range []string{store.AuthConfigPath(), store.CredentialPath("github.com")} {
			info, statErr := os.Stat(p)
			require.NoError(t, statErr)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
	}
	globalBytes, err := os.ReadFile(globalGitCfg)
	require.NoError(t, err)
	authCanon, err := CanonicalizeFSPath(store.AuthConfigPath())
	require.NoError(t, err)
	assert.Contains(t, string(globalBytes), authCanon)

	// 5. Unset works even after the bound directory is deleted on disk, and cleans up global include.
	require.NoError(t, os.RemoveAll(workDir))
	removed, err := store.UnsetBinding(ctx, ScopeDirectory, workDir, "github.com")
	require.NoError(t, err)
	assert.Len(t, removed, 1)

	_, err = os.Stat(store.AuthConfigPath())
	require.ErrorIs(t, err, os.ErrNotExist, "auth.gitconfig should be removed when last binding is unset")
	_, err = os.Stat(store.CredentialPath("github.com"))
	require.ErrorIs(t, err, os.ErrNotExist, "unused credential file should be pruned")

	globalBytes, err = os.ReadFile(globalGitCfg)
	require.NoError(t, err)
	assert.NotContains(t, string(globalBytes), authCanon)

	// 6. DeleteIdentity removes referencing bindings and identity file.
	repoDir := filepath.Join(tmp, "repo-dir", ".git")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "corp", Kind: ScopeRepository, Path: repoDir}))
	deletedCorp, removedByDel, err := store.DeleteIdentity(ctx, "corp")
	require.NoError(t, err)
	assert.Equal(t, Identity{Name: "corp", Host: "ghe.internal", Account: "alice-corp"}, deletedCorp)
	assert.Len(t, removedByDel, 1)

	_, err = store.GetIdentity("corp")
	require.ErrorIs(t, err, ErrIdentityNotFound)
	_, err = os.Stat(store.AuthConfigPath())
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestStoreGlobalIncludeOrderAndSymlinkPreservation(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	git.IsolateConfig(t)
	tmp := t.TempDir()

	dotfilesCfg := filepath.Join(tmp, "dotfiles.gitconfig")
	globalLink := filepath.Join(tmp, "global.gitconfig")
	otherInclude := filepath.Join(tmp, "other.gitconfig")
	require.NoError(t, os.WriteFile(otherInclude, []byte("[user]\n\tname = demo\n"), 0o600))
	initialGlobal := fmt.Sprintf("[include]\n\tpath = %q\n[credential]\n\thelper = existing-helper\n", filepath.ToSlash(otherInclude))
	require.NoError(t, os.WriteFile(dotfilesCfg, []byte(initialGlobal), 0o600))

	globalTarget := dotfilesCfg
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(dotfilesCfg, globalLink))
		globalTarget = globalLink
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalTarget)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	store := NewStore(StoreOptions{
		ConfigDir:       filepath.Join(tmp, "gh-config"),
		GhPath:          "/usr/local/bin/gh",
		GitClient:       &git.Client{GitPath: gitPath},
		GlobalGitConfig: globalTarget,
	})

	workDir := filepath.Join(tmp, "work")
	repoDir := filepath.Join(workDir, "app")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, gitPath, repoDir, "init", "-q")

	_, err = store.CreateIdentityAndBind(ctx, Identity{Name: "work", Host: "github.com", Account: "alice-work"}, Binding{Kind: ScopeDirectory, Path: workDir})
	require.NoError(t, err)

	// Symlink on ~/.gitconfig must remain intact.
	if runtime.GOOS != "windows" {
		linfo, lerr := os.Lstat(globalLink)
		require.NoError(t, lerr)
		assert.NotZero(t, linfo.Mode()&os.ModeSymlink, "global .gitconfig symlink must be preserved")
	}

	// auth.gitconfig include must be appended AFTER [credential] helper = existing-helper.
	rawGlobal, err := os.ReadFile(dotfilesCfg)
	require.NoError(t, err)
	idxCred := indexOf(t, string(rawGlobal), "helper = existing-helper")
	authCanon, err := CanonicalizeFSPath(store.AuthConfigPath())
	require.NoError(t, err)
	idxAuth := indexOf(t, string(rawGlobal), authCanon)
	assert.Greater(t, idxAuth, idxCred, "auth.gitconfig include must appear after global [credential]")

	// Real git inside repoDir sees gh's reset neutralize existing-helper and resolves alice-work.
	assert.Equal(t, "alice-work", gitConfigGet(t, gitPath, repoDir, "credential.https://github.com.username"))
	assert.Equal(t, "!'/usr/local/bin/gh' auth git-credential", gitConfigGet(t, gitPath, repoDir, "credential.https://github.com.helper"))

	// A subsequent SetBinding leaves global config untouched (same bytes, no duplicate include).
	beforeRebind, err := os.ReadFile(dotfilesCfg)
	require.NoError(t, err)
	workDir2 := filepath.Join(tmp, "work2")
	require.NoError(t, os.MkdirAll(workDir2, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir2}))
	afterRebind, err := os.ReadFile(dotfilesCfg)
	require.NoError(t, err)
	assert.Equal(t, string(beforeRebind), string(afterRebind))

	// A single-line `[include] path = ...` followed by another `[include]` is cleanly relocated to EOF.
	laterInclude := filepath.Join(tmp, "later.gitconfig")
	require.NoError(t, os.WriteFile(laterInclude, []byte("[credential]\n\thelper = later-helper\n"), 0o600))
	singleLine := fmt.Sprintf("[include] path = %q\n[include]\n\tpath = %q\n", authCanon, filepath.ToSlash(laterInclude))
	require.NoError(t, os.WriteFile(dotfilesCfg, []byte(singleLine), 0o600))

	workDir3 := filepath.Join(tmp, "work3")
	require.NoError(t, os.MkdirAll(workDir3, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir3}))

	relocated, err := os.ReadFile(dotfilesCfg)
	require.NoError(t, err)
	idxLater := indexOf(t, string(relocated), filepath.ToSlash(laterInclude))
	idxRelocAuth := indexOf(t, string(relocated), authCanon)
	assert.Greater(t, idxRelocAuth, idxLater, "auth.gitconfig must relocate after a trailing [include]")

	// A pre-existing `<target>.lock` blocks global config updates cleanly without
	// overwriting concurrent content in the target config file.
	lockPath := dotfilesCfg + ".lock"
	require.NoError(t, os.WriteFile(lockPath, []byte("concurrent git lock"), 0o600))
	t.Cleanup(func() { _ = os.Remove(lockPath) })

	// Force a global config edit by placing a trailing [credential] entry after auth.gitconfig.
	withTrailingCred := string(relocated) + "\n[credential]\n\thelper = concurrent-edit\n"
	require.NoError(t, os.WriteFile(dotfilesCfg, []byte(withTrailingCred), 0o600))

	workDir4 := filepath.Join(tmp, "work4")
	require.NoError(t, os.MkdirAll(workDir4, 0o755))
	err = store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir4})
	require.ErrorContains(t, err, ".lock already exists")

	// Concurrent edits in dotfilesCfg remain untouched and store binding rolled back.
	afterLockedErr, err := os.ReadFile(dotfilesCfg)
	require.NoError(t, err)
	assert.Equal(t, withTrailingCred, string(afterLockedErr))
	bindings, err := store.ListBindings()
	require.NoError(t, err)
	for _, b := range bindings {
		assert.NotEqual(t, filepath.Base(b.Path), "work4", "binding must roll back when global config lock is held")
	}
}

func TestStoreRollbackOnGlobalGitConfigFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	failGlobal := true
	store := NewStore(StoreOptions{
		ConfigDir: filepath.Join(tmp, "cfg"),
		GhPath:    "/usr/local/bin/gh",
		GitClient: &git.Client{GhPath: "/usr/local/bin/gh"},
	})
	store.globalIncludeUpdater = func(_ context.Context, _ string, _ bool) error {
		if failGlobal {
			return errors.New("simulated ~/.gitconfig write failure")
		}
		return nil
	}

	workDir := filepath.Join(tmp, "work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))

	// CreateIdentityAndBind must roll back BOTH the new identity and auth/credential files on failure.
	_, err := store.CreateIdentityAndBind(ctx, Identity{
		Name:    "auto-bob",
		Host:    "github.com",
		Account: "bob",
	}, Binding{
		Kind: ScopeDirectory,
		Path: workDir,
	})
	require.ErrorContains(t, err, "simulated ~/.gitconfig write failure")

	_, err = store.GetIdentity("auto-bob")
	require.ErrorIs(t, err, ErrIdentityNotFound, "new identity must be rolled back on global config failure")
	_, err = os.Stat(store.AuthConfigPath())
	require.ErrorIs(t, err, os.ErrNotExist, "auth.gitconfig must be rolled back")
	_, err = os.Stat(store.CredentialPath("github.com"))
	require.ErrorIs(t, err, os.ErrNotExist, "credential file must be rolled back")

	// Succeed once, then fail on a subsequent SetBinding and verify original binding stays intact.
	failGlobal = false
	_, err = store.CreateIdentityAndBind(ctx, Identity{Name: "alice-id", Host: "github.com", Account: "alice"}, Binding{Kind: ScopeDirectory, Path: workDir})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "bob-id", Host: "github.com", Account: "bob"})
	require.NoError(t, err)

	failGlobal = true
	err = store.SetBinding(ctx, Binding{Identity: "bob-id", Host: "github.com", Kind: ScopeDirectory, Path: workDir})
	require.ErrorContains(t, err, "simulated ~/.gitconfig write failure")

	bindings, err := store.ListBindings()
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	assert.Equal(t, "alice-id", bindings[0].Identity)
}

func TestStoreConcurrentFlockSafety(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store := NewStore(StoreOptions{
		ConfigDir: filepath.Join(tmp, "cfg"),
		GhPath:    "/usr/local/bin/gh",
		GitClient: &git.Client{GhPath: "/usr/local/bin/gh"},
	})
	store.globalIncludeUpdater = func(_ context.Context, _ string, _ bool) error {
		return nil
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			dir := filepath.Join(tmp, fmt.Sprintf("dir-%d", n))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				errs <- err
				return
			}
			_, err := store.CreateIdentityAndBind(ctx, Identity{
				Name:    fmt.Sprintf("id-%d", n),
				Host:    "github.com",
				Account: fmt.Sprintf("user-%d", n),
			}, Binding{
				Kind: ScopeDirectory,
				Path: dir,
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	ids, err := store.ListIdentities()
	require.NoError(t, err)
	assert.Len(t, ids, workers)
	bindings, err := store.ListBindings()
	require.NoError(t, err)
	assert.Len(t, bindings, workers)
}

func TestStoreRealGitPrecedenceAndUnboundIsolation(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	ctx := context.Background()
	store, tmp, globalGitCfg := newIsolatedTestStore(t)

	// Install a pre-existing non-gh helper in global Git config before any binding.
	require.NoError(t, os.WriteFile(globalGitCfg, []byte("[credential]\n\thelper = existing-helper\n"), 0o600))

	_, err = store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "alice-work"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "team", Host: "github.com", Account: "alice-team"})
	require.NoError(t, err)
	_, err = store.CreateIdentity(ctx, Identity{Name: "override", Host: "github.com", Account: "alice-repo"})
	require.NoError(t, err)

	workDir := filepath.Join(tmp, "work")
	teamDir := filepath.Join(workDir, "team")
	repoInWork := filepath.Join(workDir, "repo-a")
	repoInTeam := filepath.Join(teamDir, "repo-b")
	extWorktree := filepath.Join(tmp, "external-wt")
	unboundRepo := filepath.Join(tmp, "unbound")

	for _, r := range []string{repoInWork, repoInTeam, unboundRepo} {
		require.NoError(t, os.MkdirAll(r, 0o755))
		runGit(t, gitPath, r, "init", "-q")
		runGit(t, gitPath, r, "-c", "user.name=test", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init")
	}
	runGit(t, gitPath, repoInTeam, "worktree", "add", "-q", "-b", "wt", extWorktree)

	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "work", Host: "github.com", Kind: ScopeDirectory, Path: workDir}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "team", Host: "github.com", Kind: ScopeDirectory, Path: teamDir}))
	require.NoError(t, store.SetBinding(ctx, Binding{Identity: "override", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(repoInTeam, ".git")}))

	// 1. repoInWork matches /work directory binding.
	assert.Equal(t, "alice-work", gitConfigGet(t, gitPath, repoInWork, "credential.https://github.com.username"))
	assert.Equal(t, "alice-work", gitConfigGet(t, gitPath, repoInWork, "credential.https://gist.github.com.username"))

	// 2. repoInTeam and its external linked worktree match repository binding over directory bindings.
	assert.Equal(t, "alice-repo", gitConfigGet(t, gitPath, repoInTeam, "credential.https://github.com.username"))
	assert.Equal(t, "alice-repo", gitConfigGet(t, gitPath, extWorktree, "credential.https://github.com.username"))

	// 3. Unsetting repository binding exposes the deeper /work/team directory binding on both main repo and external worktree.
	_, err = store.UnsetBinding(ctx, ScopeRepository, filepath.Join(repoInTeam, ".git"), "github.com")
	require.NoError(t, err)
	assert.Equal(t, "alice-team", gitConfigGet(t, gitPath, repoInTeam, "credential.https://github.com.username"))
	assert.Equal(t, "alice-team", gitConfigGet(t, gitPath, extWorktree, "credential.https://github.com.username"))

	// 4. Unbound repository receives NO gh username and keeps its pre-existing global helper untouched.
	cmd := exec.Command(gitPath, "config", "--get", "credential.https://github.com.username")
	cmd.Dir = unboundRepo
	out, err := cmd.Output()
	require.Error(t, err, "unbound repo must not receive gh credential username, got %q", string(out))
	assert.Equal(t, "existing-helper", gitConfigGet(t, gitPath, unboundRepo, "credential.helper"))
}

func TestStoreDeleteIdentityIfUnchanged(t *testing.T) {
	store, _, _ := newIsolatedTestStore(t)
	ctx := t.Context()

	orig, err := store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "bob"})
	require.NoError(t, err)
	workDir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{
		Identity: "work",
		Host:     "github.com",
		Kind:     ScopeDirectory,
		Path:     workDir,
	}))
	origBindings, err := store.BindingsForIdentity("work")
	require.NoError(t, err)

	// Rejects deletion when bindings changed since inspection.
	extraDir := filepath.Join(t.TempDir(), "extra")
	require.NoError(t, os.MkdirAll(extraDir, 0o755))
	require.NoError(t, store.SetBinding(ctx, Binding{
		Identity: "work",
		Host:     "github.com",
		Kind:     ScopeDirectory,
		Path:     extraDir,
	}))
	_, _, err = store.DeleteIdentityIfUnchanged(ctx, "work", orig, origBindings)
	require.ErrorIs(t, err, ErrIdentityChanged)
	got, err := store.GetIdentity("work")
	require.NoError(t, err)
	assert.Equal(t, "bob", got.Account)

	// Rejects deletion when the identity was replaced for another account.
	deletedOrig, _, err := store.DeleteIdentity(ctx, "work")
	require.NoError(t, err)
	assert.Equal(t, orig, deletedOrig)
	replacement, err := store.CreateIdentity(ctx, Identity{Name: "work", Host: "github.com", Account: "alice"})
	require.NoError(t, err)
	_, _, err = store.DeleteIdentityIfUnchanged(ctx, "work", orig, nil)
	require.ErrorIs(t, err, ErrIdentityChanged)
	got, err = store.GetIdentity("work")
	require.NoError(t, err)
	assert.Equal(t, "alice", got.Account)

	// Succeeds when both identity and bindings match.
	deletedRep, removed, err := store.DeleteIdentityIfUnchanged(ctx, "work", replacement, nil)
	require.NoError(t, err)
	assert.Equal(t, replacement, deletedRep)
	assert.Empty(t, removed)
	_, err = store.GetIdentity("work")
	require.ErrorIs(t, err, ErrIdentityNotFound)
}

func runGit(t *testing.T, gitPath, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitPath, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return string(out)
}

func gitConfigGet(t *testing.T, gitPath, dir, key string) string {
	t.Helper()
	cmd := exec.Command(gitPath, "config", "--get", key)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git config --get %s failed: %s", key, string(out))
	return trimNewlines(string(out))
}

func trimNewlines(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

func TestGitAttributionValidationAndRendering(t *testing.T) {
	t.Run("NormalizeGitName and NormalizeGitEmail", func(t *testing.T) {
		gotName, err := NormalizeGitName("  Mislav Marohnić  ")
		require.NoError(t, err)
		assert.Equal(t, "Mislav Marohnić", gotName)

		gotEmail, err := NormalizeGitEmail("  ada+work@example.com  ")
		require.NoError(t, err)
		assert.Equal(t, "ada+work@example.com", gotEmail)

		exactMax := strings.Repeat("a", maxGitAttributionLen)
		gotMax, err := NormalizeGitName(exactMax)
		require.NoError(t, err)
		assert.Equal(t, exactMax, gotMax)

		tooLong := strings.Repeat("a", maxGitAttributionLen+1)
		_, err = NormalizeGitName(tooLong)
		require.ErrorContains(t, err, "at most 512 bytes")
		_, err = NormalizeGitEmail(tooLong)
		require.ErrorContains(t, err, "at most 512 bytes")

		for _, invalid := range []string{
			"",
			"   ",
			"Ada\nLovelace",
			"Ada\rLovelace",
			"Ada\tLovelace",
			"\tAda",
			"Ada\x00Lovelace",
			"Ada\x1fLovelace",
			"Ada\x7fLovelace",
			string([]byte{0xff, 0xfe}),
		} {
			_, err := NormalizeGitName(invalid)
			require.Error(t, err, "expected invalid git name %q", invalid)
			_, err = NormalizeGitEmail(invalid)
			require.Error(t, err, "expected invalid git email %q", invalid)
		}
	})

	t.Run("zero-blast-radius identity rendering and round-trip", func(t *testing.T) {
		plain := Identity{Name: "plain", Host: "github.com", Account: "alice"}
		plainRaw := string(renderIdentityConfig(plain))
		assert.NotContains(t, plainRaw, "[user]")
		assert.NotContains(t, plainRaw, "gitName")
		assert.NotContains(t, plainRaw, "gitEmail")
		parsedPlain, err := parseIdentityConfig([]byte(plainRaw))
		require.NoError(t, err)
		assert.Equal(t, plain, parsedPlain)

		nameOnly := Identity{Name: "name-only", Host: "github.com", Account: "alice", GitName: `Ada "O'Connor" #1; \ Mislav Marohnić`}
		nameOnlyRaw := string(renderIdentityConfig(nameOnly))
		assert.Contains(t, nameOnlyRaw, "[user]\n")
		assert.Contains(t, nameOnlyRaw, "\tname = ")
		assert.NotContains(t, nameOnlyRaw, "\temail = ")
		assert.Contains(t, nameOnlyRaw, "\tgitName = ")
		assert.NotContains(t, nameOnlyRaw, "\tgitEmail = ")
		parsedNameOnly, err := parseIdentityConfig([]byte(nameOnlyRaw))
		require.NoError(t, err)
		assert.Equal(t, nameOnly, parsedNameOnly)

		emailOnly := Identity{Name: "email-only", Host: "github.com", Account: "alice", GitEmail: "ada@work.example"}
		emailOnlyRaw := string(renderIdentityConfig(emailOnly))
		assert.Contains(t, emailOnlyRaw, "[user]\n\temail = \"ada@work.example\"\n")
		assert.NotContains(t, emailOnlyRaw, "\tgitName = ")
		parsedEmailOnly, err := parseIdentityConfig([]byte(emailOnlyRaw))
		require.NoError(t, err)
		assert.Equal(t, emailOnly, parsedEmailOnly)

		both := Identity{Name: "both", Host: "github.com", Account: "alice", GitName: "Ada Lovelace", GitEmail: "ada@work.example"}
		bothRaw := string(renderIdentityConfig(both))
		assert.Contains(t, bothRaw, "[user]\n\tname = \"Ada Lovelace\"\n\temail = \"ada@work.example\"\n")
		parsedBoth, err := parseIdentityConfig([]byte(bothRaw))
		require.NoError(t, err)
		assert.Equal(t, both, parsedBoth)
	})
}

func TestUpdateIdentityAndScopedGitAttribution(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
	require.NoError(t, os.WriteFile(globalGitCfg, []byte("[user]\n\tname = Global User\n\temail = global@example.com\n"), 0o600))

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := NewStore(StoreOptions{
		ConfigDir: cfgDir,
		GhPath:    "/usr/local/bin/gh",
		GitClient: gc,
	})

	created, err := store.CreateIdentity(t.Context(), Identity{
		Name:    "work",
		Host:    "github.com",
		Account: "alice-work",
	})
	require.NoError(t, err)
	assert.Empty(t, created.GitName)
	assert.Empty(t, created.GitEmail)

	// Bind one repo and leave another repo unbound.
	boundRepo := filepath.Join(tmp, "bound-repo")
	unboundRepo := filepath.Join(tmp, "unbound-repo")
	require.NoError(t, os.MkdirAll(boundRepo, 0o755))
	require.NoError(t, os.MkdirAll(unboundRepo, 0o755))
	runGit(t, gitPath, boundRepo, "init")
	runGit(t, gitPath, unboundRepo, "init")

	require.NoError(t, store.SetBinding(t.Context(), Binding{
		Identity: "work",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     filepath.Join(boundRepo, ".git"),
	}))

	// Without attribution configured, both repos inherit global user.name and user.email.
	assert.Equal(t, "Global User", gitConfigGet(t, gitPath, boundRepo, "user.name"))
	assert.Equal(t, "global@example.com", gitConfigGet(t, gitPath, boundRepo, "user.email"))

	// Snapshot auth.gitconfig and global.gitconfig before UpdateIdentity to verify neither is rewritten.
	authBefore, err := os.ReadFile(store.AuthConfigPath())
	require.NoError(t, err)
	globalBefore, err := os.ReadFile(globalGitCfg)
	require.NoError(t, err)

	// Reject mutating immutable Name, Host, or Account.
	_, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.Account = "other"
		return nil
	})
	require.ErrorContains(t, err, "immutable")
	_, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.Host = "enterprise.internal"
		return nil
	})
	require.ErrorContains(t, err, "immutable")
	_, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.Name = "renamed"
		return nil
	})
	require.ErrorContains(t, err, "immutable")

	// Reject invalid attribution without touching disk.
	_, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.GitName = "Bad\nName"
		return nil
	})
	require.ErrorContains(t, err, "control characters")

	// Set only GitName first: bound repo overrides user.name while keeping global user.email.
	updated, err := store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.GitName = "  Ada Work  "
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "Ada Work", updated.GitName)
	assert.Empty(t, updated.GitEmail)
	assert.Equal(t, "Ada Work", gitConfigGet(t, gitPath, boundRepo, "user.name"))
	assert.Equal(t, "global@example.com", gitConfigGet(t, gitPath, boundRepo, "user.email"))
	assert.Equal(t, "Global User", gitConfigGet(t, gitPath, unboundRepo, "user.name"))

	// Set GitEmail while preserving GitName.
	updated, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.GitEmail = "ada@corp.example"
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "Ada Work", updated.GitName)
	assert.Equal(t, "ada@corp.example", updated.GitEmail)
	assert.Equal(t, "Ada Work", gitConfigGet(t, gitPath, boundRepo, "user.name"))
	assert.Equal(t, "ada@corp.example", gitConfigGet(t, gitPath, boundRepo, "user.email"))
	assert.Equal(t, "Global User", gitConfigGet(t, gitPath, unboundRepo, "user.name"))
	assert.Equal(t, "global@example.com", gitConfigGet(t, gitPath, unboundRepo, "user.email"))

	// Clear both attribution fields: [user] disappears and bound repo returns to global values.
	updated, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
		id.GitName = ""
		id.GitEmail = ""
		return nil
	})
	require.NoError(t, err)
	assert.Empty(t, updated.GitName)
	assert.Empty(t, updated.GitEmail)
	idRaw, err := os.ReadFile(store.IdentityPath("work"))
	require.NoError(t, err)
	assert.NotContains(t, string(idRaw), "[user]")
	assert.Equal(t, "Global User", gitConfigGet(t, gitPath, boundRepo, "user.name"))
	assert.Equal(t, "global@example.com", gitConfigGet(t, gitPath, boundRepo, "user.email"))

	// auth.gitconfig and global.gitconfig were never mutated by UpdateIdentity.
	authAfter, err := os.ReadFile(store.AuthConfigPath())
	require.NoError(t, err)
	globalAfter, err := os.ReadFile(globalGitCfg)
	require.NoError(t, err)
	assert.Equal(t, authBefore, authAfter)
	assert.Equal(t, globalBefore, globalAfter)

	// Missing identity returns ErrIdentityNotFound.
	_, err = store.UpdateIdentity(t.Context(), "missing", func(id *Identity) error { return nil })
	require.ErrorIs(t, err, ErrIdentityNotFound)

	// Refuses to edit a symlinked identity file without modifying symlink or target.
	if runtime.GOOS != "windows" {
		targetFile := filepath.Join(tmp, "external-identity.gitconfig")
		origData := renderIdentityConfig(Identity{Name: "linked", Host: "github.com", Account: "alice"})
		require.NoError(t, os.WriteFile(targetFile, origData, 0o600))
		require.NoError(t, os.Symlink(targetFile, store.IdentityPath("linked")))

		_, err = store.UpdateIdentity(t.Context(), "linked", func(id *Identity) error {
			id.GitName = "Should Not Write"
			return nil
		})
		require.ErrorContains(t, err, "symbolic link")

		info, lstatErr := os.Lstat(store.IdentityPath("linked"))
		require.NoError(t, lstatErr)
		assert.NotZero(t, info.Mode()&os.ModeSymlink)
		gotTarget, readErr := os.ReadFile(targetFile)
		require.NoError(t, readErr)
		assert.Equal(t, origData, gotTarget)
	}
}

func TestStoreResetAndCorruptedRecovery(t *testing.T) {
	t.Run("empty store reset is a no-op and does not create files", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "missing-gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.False(t, inspect.HasAnything())
		assert.NoError(t, inspect.GlobalIncludeCheckErr)

		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.False(t, res.AnythingRemoved())

		_, statErr := os.Stat(cfgDir)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("resets all managed files and global include while preserving unrelated files and hosts.yml", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[user]\n\tname = Keep Me\n"), 0o600))

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})

		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work", Host: "github.com", Account: "alice", GitName: "Alice Work"})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "corp", Host: "enterprise.internal", Account: "octocat"})
		require.NoError(t, err)

		workDir := filepath.Join(tmp, "work")
		require.NoError(t, os.MkdirAll(workDir, 0o755))
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeDirectory,
			Path:     workDir,
		}))

		// Place unrelated user files alongside managed files to verify they survive reset.
		hostsFile := filepath.Join(cfgDir, "hosts.yml")
		require.NoError(t, os.WriteFile(hostsFile, []byte("github.com:\n  user: alice\n"), 0o600))
		keepNote := filepath.Join(cfgDir, "identities", "notes.txt")
		require.NoError(t, os.WriteFile(keepNote, []byte("user note"), 0o600))

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.True(t, inspect.HasAnything())
		assert.Equal(t, []string{"corp", "work"}, inspect.IdentityFiles)
		assert.Empty(t, inspect.MalformedIdentities)
		assert.Equal(t, []string{"github.com.gitconfig"}, inspect.CredentialFiles)
		assert.True(t, inspect.HasAuthConfig)
		assert.True(t, inspect.BindingsParseable)
		assert.Equal(t, 1, inspect.BindingsCount)
		assert.True(t, inspect.GlobalIncludePresent)

		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.True(t, res.AnythingRemoved())
		assert.Equal(t, []string{"corp", "work"}, res.RemovedIdentities)
		assert.Equal(t, []string{"github.com.gitconfig"}, res.RemovedCredentials)
		assert.True(t, res.AuthConfigRemoved)
		assert.True(t, res.BindingsParseable)
		assert.Equal(t, 1, res.BindingsRemoved)
		assert.True(t, res.GlobalIncludeRemoved)

		// Managed files and empty credentials/ dir are removed.
		_, err = os.Stat(store.AuthConfigPath())
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(store.IdentityPath("work"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(filepath.Join(cfgDir, credentialsSubdir))
		require.ErrorIs(t, err, os.ErrNotExist)

		// Unrelated files and non-empty identities/ dir survive, and global config keeps [user].
		hostsData, err := os.ReadFile(hostsFile)
		require.NoError(t, err)
		assert.Contains(t, string(hostsData), "user: alice")
		noteData, err := os.ReadFile(keepNote)
		require.NoError(t, err)
		assert.Equal(t, "user note", string(noteData))

		globalData, err := os.ReadFile(globalGitCfg)
		require.NoError(t, err)
		assert.Contains(t, string(globalData), "name = Keep Me")
		assert.NotContains(t, string(globalData), "auth.gitconfig")
	})

	t.Run("recovers cleanly when auth.gitconfig, identity, and credential configs are corrupted", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})

		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work", Host: "github.com", Account: "alice"})
		require.NoError(t, err)
		workDir := filepath.Join(tmp, "work")
		require.NoError(t, os.MkdirAll(workDir, 0o755))
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeDirectory,
			Path:     workDir,
		}))

		// Corrupt every managed file on disk while global.gitconfig still includes auth.gitconfig.
		require.NoError(t, os.WriteFile(store.AuthConfigPath(), []byte("[broken\n\tgarbage\n"), 0o600))
		require.NoError(t, os.WriteFile(store.IdentityPath("work"), []byte("[broken-identity\n"), 0o600))
		require.NoError(t, os.WriteFile(store.CredentialPath("github.com"), []byte("[broken-cred\n"), 0o600))

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.True(t, inspect.HasAnything())
		assert.Equal(t, []string{"work"}, inspect.IdentityFiles)
		assert.Equal(t, []string{"work"}, inspect.MalformedIdentities)
		assert.True(t, inspect.HasAuthConfig)
		assert.False(t, inspect.BindingsParseable)
		assert.True(t, inspect.GlobalIncludePresent)

		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.True(t, res.AnythingRemoved())
		assert.True(t, res.GlobalIncludeRemoved)
		assert.True(t, res.AuthConfigRemoved)
		assert.False(t, res.BindingsParseable)
		assert.Equal(t, []string{"work"}, res.RemovedIdentities)
		assert.Equal(t, []string{"github.com.gitconfig"}, res.RemovedCredentials)

		// Empty identities/ and credentials/ directories are removed too.
		_, err = os.Stat(filepath.Join(cfgDir, identitiesSubdir))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(filepath.Join(cfgDir, credentialsSubdir))
		require.ErrorIs(t, err, os.ErrNotExist)

		// Global Git config is valid again and no longer includes auth.gitconfig.
		globalData, err := os.ReadFile(globalGitCfg)
		require.NoError(t, err)
		assert.NotContains(t, string(globalData), "auth.gitconfig")
		_ = runGit(t, gitPath, tmp, "config", "--global", "--list")
	})

	t.Run("stops before deleting local files when global include removal fails", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})
		store.globalIncludeUpdater = func(_ context.Context, _ string, present bool) error {
			if !present {
				return errors.New("global config locked")
			}
			return nil
		}

		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work", Host: "github.com", Account: "alice"})
		require.NoError(t, err)
		workDir := filepath.Join(tmp, "work")
		require.NoError(t, os.MkdirAll(workDir, 0o755))
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeDirectory,
			Path:     workDir,
		}))

		_, err = store.Reset(t.Context())
		require.ErrorContains(t, err, "global config locked")

		// Local managed files must still exist because global removal failed first.
		_, err = os.Stat(store.AuthConfigPath())
		require.NoError(t, err)
		_, err = os.Stat(store.IdentityPath("work"))
		require.NoError(t, err)
		_, err = os.Stat(store.CredentialPath("github.com"))
		require.NoError(t, err)
	})

	t.Run("does not follow symlinked managed directories or symlink entries", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix symlink permissions")
		}
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		outsideDir := filepath.Join(tmp, "outside")
		require.NoError(t, os.MkdirAll(cfgDir, 0o700))
		require.NoError(t, os.MkdirAll(outsideDir, 0o700))

		victimInDir := filepath.Join(outsideDir, "victim.gitconfig")
		victimFile := filepath.Join(tmp, "victim-cred.gitconfig")
		require.NoError(t, os.WriteFile(victimInDir, []byte("keep-dir-victim"), 0o600))
		require.NoError(t, os.WriteFile(victimFile, []byte("keep-file-victim"), 0o600))

		// Point identities/ at an external directory, and place a symlinked .gitconfig inside real credentials/.
		require.NoError(t, os.Symlink(outsideDir, filepath.Join(cfgDir, identitiesSubdir)))
		credDir := filepath.Join(cfgDir, credentialsSubdir)
		require.NoError(t, os.MkdirAll(credDir, 0o700))
		require.NoError(t, os.Symlink(victimFile, filepath.Join(credDir, "linked.gitconfig")))
		require.NoError(t, os.WriteFile(filepath.Join(credDir, "real.gitconfig"), []byte("[credential]\n"), 0o600))

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.Empty(t, inspect.IdentityFiles)
		assert.Equal(t, []string{"real.gitconfig"}, inspect.CredentialFiles)

		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.Empty(t, res.RemovedIdentities)
		assert.Equal(t, []string{"real.gitconfig"}, res.RemovedCredentials)

		// External targets and symlink entries must remain intact.
		gotDirVictim, err := os.ReadFile(victimInDir)
		require.NoError(t, err)
		assert.Equal(t, "keep-dir-victim", string(gotDirVictim))

		gotFileVictim, err := os.ReadFile(victimFile)
		require.NoError(t, err)
		assert.Equal(t, "keep-file-victim", string(gotFileVictim))

		info, err := os.Lstat(filepath.Join(cfgDir, identitiesSubdir))
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink)

		info, err = os.Lstat(filepath.Join(credDir, "linked.gitconfig"))
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink)
	})

	t.Run("serializes dangling global include removal behind identities.lock", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
		})

		authCanon := store.canonicalManagedPath(store.AuthConfigPath())
		require.NoError(t, os.WriteFile(globalGitCfg, []byte(fmt.Sprintf("[include]\n\tpath = %q\n", authCanon)), 0o600))

		// Lock identities.lock and prove Reset waits for it.
		unlock, err := acquireLock(t.Context(), store.lockPath())
		require.NoError(t, err)

		done := make(chan ResetResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, rErr := store.Reset(t.Context())
			if rErr != nil {
				errCh <- rErr
				return
			}
			done <- r
		}()

		select {
		case <-done:
			t.Fatal("Reset completed while identities.lock was still held")
		case err := <-errCh:
			t.Fatalf("Reset errored while identities.lock was still held: %v", err)
		default:
		}

		unlock()

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case res := <-done:
			assert.True(t, res.GlobalIncludeRemoved)
		}

		globalData, err := os.ReadFile(globalGitCfg)
		require.NoError(t, err)
		assert.NotContains(t, string(globalData), "auth.gitconfig")
	})
}

func TestRelocateGlobalIncludePastTrailingUserSection(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

	gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
	store := NewStore(StoreOptions{
		ConfigDir: cfgDir,
		GhPath:    "/usr/local/bin/gh",
		GitClient: gc,
	})

	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:     "work",
		Host:     "github.com",
		Account:  "alice",
		GitName:  "Alice Work",
		GitEmail: "alice@corp.example",
	})
	require.NoError(t, err)

	repoDir := filepath.Join(tmp, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, gitPath, repoDir, "init")

	// Place [include] path = auth.gitconfig BEFORE a trailing [user] section.
	authCanon := store.canonicalManagedPath(store.AuthConfigPath())
	initialGlobal := fmt.Sprintf("[include]\n\tpath = %q\n\n[user]\n\tname = Trailing Global\n\temail = trailing@example.com\n", authCanon)
	require.NoError(t, os.WriteFile(globalGitCfg, []byte(initialGlobal), 0o600))

	require.NoError(t, store.SetBinding(t.Context(), Binding{
		Identity: "work",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     filepath.Join(repoDir, ".git"),
	}))

	// auth.gitconfig must be relocated after trailing [user] so identity attribution wins.
	globalData, err := os.ReadFile(globalGitCfg)
	require.NoError(t, err)
	assert.Greater(t, indexOf(t, string(globalData), authCanon), indexOf(t, string(globalData), "Trailing Global"))
	assert.Equal(t, "Alice Work", gitConfigGet(t, gitPath, repoDir, "user.name"))
	assert.Equal(t, "alice@corp.example", gitConfigGet(t, gitPath, repoDir, "user.email"))
}

func TestGitUserHomeDirPrecedence(t *testing.T) {
	makeLookup := func(vals map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := vals[k]
			return v, ok
		}
	}
	alwaysDir := func(string) bool { return true }
	neverDir := func(string) bool { return false }
	fallbackHome := func() (string, error) { return "/fallback/home", nil }

	t.Run("Windows prefers HOME over HOMEDRIVE+HOMEPATH and USERPROFILE", func(t *testing.T) {
		got, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"HOME":        `C:\git-home`,
			"HOMEDRIVE":   `D:`,
			"HOMEPATH":    `\drive-home`,
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `C:\git-home`, got)
	})

	t.Run("Windows falls back to existing HOMEDRIVE+HOMEPATH before USERPROFILE", func(t *testing.T) {
		got, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"HOMEDRIVE":   `D:`,
			"HOMEPATH":    `\drive-home`,
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `D:\drive-home`, got)
	})

	t.Run("Windows skips missing HOMEDRIVE+HOMEPATH directory and falls back to USERPROFILE", func(t *testing.T) {
		got, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"HOMEDRIVE":   `H:`,
			"HOMEPATH":    `\disconnected-share`,
			"USERPROFILE": `C:\Users\profile`,
		}), neverDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `C:\Users\profile`, got)
	})

	t.Run("Windows skips SystemRoot system32 HOMEDRIVE+HOMEPATH and falls back to USERPROFILE", func(t *testing.T) {
		got, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"SystemRoot":  `C:\Windows`,
			"HOMEDRIVE":   `C:`,
			"HOMEPATH":    `\Windows\System32`,
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `C:\Users\profile`, got)

		gotSubdir, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"SystemRoot":  `D:\WinOS`,
			"HOMEDRIVE":   `D:`,
			"HOMEPATH":    `\WinOS\system32\config\systemprofile`,
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `C:\Users\profile`, gotSubdir)
	})

	t.Run("Windows falls back to USERPROFILE when HOME and HOMEDRIVE+HOMEPATH unset", func(t *testing.T) {
		got, err := gitUserHomeDirFor(true, makeLookup(map[string]string{
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, `C:\Users\profile`, got)
	})

	t.Run("Unix uses os.UserHomeDir", func(t *testing.T) {
		got, err := gitUserHomeDirFor(false, makeLookup(map[string]string{
			"USERPROFILE": `C:\Users\profile`,
		}), alwaysDir, fallbackHome)
		require.NoError(t, err)
		assert.Equal(t, "/fallback/home", got)
	})
}

func TestCrossHostAttributionConflictsAndNestedWarnings(t *testing.T) {
	git.IsolateConfig(t)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "gh-config")
	globalGitCfg := filepath.Join(tmp, "global.gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

	store := NewStore(StoreOptions{
		ConfigDir: cfgDir,
		GhPath:    "/usr/local/bin/gh",
		GitClient: &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"},
	})

	parentDir := filepath.Join(tmp, "work")
	repoDir := filepath.Join(parentDir, "app")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	runGit(t, gitPath, repoDir, "init")
	repoGitDir := filepath.Join(repoDir, ".git")

	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:     "gh-work",
		Host:     "github.com",
		Account:  "alice",
		GitName:  "Alice Public",
		GitEmail: "alice@public.example",
	})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:     "ghe-conflict",
		Host:     "enterprise.internal",
		Account:  "alice-corp",
		GitName:  "Alice Corp",
		GitEmail: "alice@corp.example",
	})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:    "ghe-plain",
		Host:    "enterprise.internal",
		Account: "alice-corp",
	})
	require.NoError(t, err)

	// Bind gh-work to repoDir.
	require.NoError(t, store.SetBinding(t.Context(), Binding{
		Identity: "gh-work",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     repoGitDir,
	}))

	// Bind-time rejection via SetBinding on conflicting cross-host attribution.
	err = store.SetBinding(t.Context(), Binding{
		Identity: "ghe-conflict",
		Host:     "enterprise.internal",
		Kind:     ScopeRepository,
		Path:     repoGitDir,
	})
	require.ErrorContains(t, err, "conflicting Git user.name")
	require.ErrorContains(t, err, "only supports one user.name and user.email")

	// Bind-time rejection via CreateIdentityAndBind rolls back the newly created identity file.
	_, err = store.CreateIdentityAndBind(t.Context(), Identity{
		Name:     "ghe-auto-conflict",
		Host:     "enterprise.internal",
		Account:  "alice-corp",
		GitEmail: "different@corp.example",
	}, Binding{
		Kind: ScopeRepository,
		Path: repoGitDir,
	})
	require.ErrorContains(t, err, "conflicting Git user.email")
	_, statErr := os.Stat(store.IdentityPath("ghe-auto-conflict"))
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// Binding a non-attributed identity on another host for the same repo succeeds and warns about inheritance.
	require.NoError(t, store.SetBinding(t.Context(), Binding{
		Identity: "ghe-plain",
		Host:     "enterprise.internal",
		Kind:     ScopeRepository,
		Path:     repoGitDir,
	}))
	sameScopeWarnings := store.NestedAttributionWarnings(
		Identity{Name: "ghe-plain", Host: "enterprise.internal", Account: "alice-corp"},
		[]Binding{{Identity: "ghe-plain", Host: "enterprise.internal", Kind: ScopeRepository, Path: repoGitDir}},
	)
	assert.Len(t, sameScopeWarnings, 2)

	// Edit-time rejection when updating ghe-plain to a conflicting GitEmail.
	_, err = store.UpdateIdentity(t.Context(), "ghe-plain", func(id *Identity) error {
		id.GitEmail = "other@corp.example"
		return nil
	})
	require.ErrorContains(t, err, "conflicting Git user.email")
	stillPlain, err := store.GetIdentity("ghe-plain")
	require.NoError(t, err)
	assert.Empty(t, stillPlain.GitEmail)

	// Edit-time succeeds when matching identical GitName/GitEmail.
	updated, err := store.UpdateIdentity(t.Context(), "ghe-plain", func(id *Identity) error {
		id.GitName = "Alice Public"
		id.GitEmail = "alice@public.example"
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "Alice Public", updated.GitName)

	// Nested ancestor/descendant inheritance warnings.
	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:     "parent-id",
		Host:     "github.com",
		Account:  "alice",
		GitName:  "Parent Corp",
		GitEmail: "parent@corp.example",
	})
	require.NoError(t, err)
	require.NoError(t, store.SetBinding(t.Context(), Binding{
		Identity: "parent-id",
		Host:     "github.com",
		Kind:     ScopeDirectory,
		Path:     parentDir,
	}))

	childRepo := filepath.Join(parentDir, "child")
	require.NoError(t, os.MkdirAll(childRepo, 0o755))
	runGit(t, gitPath, childRepo, "init")
	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:    "child-id",
		Host:    "github.com",
		Account: "bob",
	})
	require.NoError(t, err)
	childBinding := Binding{
		Identity: "child-id",
		Host:     "github.com",
		Kind:     ScopeRepository,
		Path:     filepath.Join(childRepo, ".git"),
	}
	require.NoError(t, store.SetBinding(t.Context(), childBinding))

	childWarnings := store.NestedAttributionWarnings(
		Identity{Name: "child-id", Host: "github.com", Account: "bob"},
		[]Binding{childBinding},
	)
	require.Len(t, childWarnings, 2)
	assert.Contains(t, childWarnings[0], `will inherit user.email "parent@corp.example"`)
	assert.Contains(t, childWarnings[1], `will inherit user.name "Parent Corp"`)

	// 3-level hierarchy: /work (top) -> /work/team (mid, name only) -> /work/team/leaf (unattributed).
	// Top only wins user.email in leaf because mid overrides user.name.
	midDir := filepath.Join(parentDir, "team")
	leafRepo := filepath.Join(midDir, "leaf")
	require.NoError(t, os.MkdirAll(leafRepo, 0o755))
	runGit(t, gitPath, leafRepo, "init")

	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:    "mid-id",
		Host:    "github.com",
		Account: "alice",
		GitName: "Team Author",
	})
	require.NoError(t, err)
	_, err = store.CreateIdentity(t.Context(), Identity{
		Name:    "leaf-id",
		Host:    "github.com",
		Account: "bob",
	})
	require.NoError(t, err)
	midBinding := Binding{Identity: "mid-id", Host: "github.com", Kind: ScopeDirectory, Path: midDir}
	leafBinding := Binding{Identity: "leaf-id", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(leafRepo, ".git")}
	require.NoError(t, store.SetBinding(t.Context(), midBinding))
	require.NoError(t, store.SetBinding(t.Context(), leafBinding))

	parentID, err := store.GetIdentity("parent-id")
	require.NoError(t, err)
	parentBinding := Binding{Identity: "parent-id", Host: "github.com", Kind: ScopeDirectory, Path: parentDir}
	topWarnings := store.NestedAttributionWarnings(parentID, []Binding{parentBinding})
	joinedTop := strings.Join(topWarnings, "\n")
	// leaf-id should only warn for user.email (mid-id wins user.name in leaf-id).
	assert.Contains(t, joinedTop, `identity "leaf-id") does not set user.email and will inherit "parent@corp.example"`)
	assert.NotContains(t, joinedTop, `identity "leaf-id") does not set user.name`)
	assert.Contains(t, joinedTop, `identity "mid-id") does not set user.email and will inherit "parent@corp.example"`)

	// leaf-id itself sees user.name from mid-id and user.email from parent-id.
	leafWarnings := store.NestedAttributionWarnings(
		Identity{Name: "leaf-id", Host: "github.com", Account: "bob"},
		[]Binding{leafBinding},
	)
	require.Len(t, leafWarnings, 2)
	joinedLeaf := strings.Join(leafWarnings, "\n")
	assert.Contains(t, joinedLeaf, `will inherit user.name "Team Author" from ancestor directory binding`)
	assert.Contains(t, joinedLeaf, `identity "mid-id"`)
	assert.Contains(t, joinedLeaf, `will inherit user.email "parent@corp.example" from ancestor directory binding`)
	assert.Contains(t, joinedLeaf, `identity "parent-id"`)

	// Once mid-id also sets GitEmail, parent-id emits no warnings for mid-id or leaf-id.
	_, err = store.UpdateIdentity(t.Context(), "mid-id", func(id *Identity) error {
		id.GitEmail = "team@corp.example"
		return nil
	})
	require.NoError(t, err)
	topWarningsAfter := store.NestedAttributionWarnings(parentID, []Binding{parentBinding})
	joinedTopAfter := strings.Join(topWarningsAfter, "\n")
	assert.NotContains(t, joinedTopAfter, `identity "mid-id"`)
	assert.NotContains(t, joinedTopAfter, `identity "leaf-id"`)
}

func TestOwnerValidationAndStoreLifecycle(t *testing.T) {
	t.Run("NormalizeOwner", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{in: "a", want: "a"},
			{in: "Acme-Org1", want: "acme-org1"},
			{in: "my--emu", want: "my--emu"},
			{in: "WilMartin_Microsoft", want: "wilmartin_microsoft"},
			{in: strings.Repeat("a", 64), want: strings.Repeat("a", 64)},
		} {
			got, err := NormalizeOwner(tc.in)
			require.NoError(t, err, tc.in)
			assert.Equal(t, tc.want, got)
		}
		for _, invalid := range []string{
			"",
			" ",
			" acme",
			"acme ",
			"-acme",
			"acme-",
			"_acme",
			"acme_",
			"acme*org",
			"acme?org",
			"acme/repo",
			"acme.org",
			"acme\norg",
			strings.Repeat("a", 65),
		} {
			_, err := NormalizeOwner(invalid)
			require.Error(t, err, "expected invalid owner %q", invalid)
		}
	})

	t.Run("ExtractGitPathOwner", func(t *testing.T) {
		owner, ok := ExtractGitPathOwner("/My-Org/app.git")
		assert.True(t, ok)
		assert.Equal(t, "my-org", owner)

		owner, ok = ExtractGitPathOwner("acme/repo")
		assert.True(t, ok)
		assert.Equal(t, "acme", owner)

		for _, bad := range []string{"", "/", "/acme", "/acme/", "bad.owner/repo"} {
			_, ok := ExtractGitPathOwner(bad)
			assert.False(t, ok, "expected no owner for %q", bad)
		}
	})

	t.Run("owner binding creates isolated *-owner.gitconfig, matches Git hasconfig, and prunes cleanly", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		// Seed a pre-include global credential username to verify owner credential config clears it.
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[credential \"https://github.com\"]\n\tusername = alice\n"), 0o600))
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		require.NoError(t, CheckGitVersionForOwner(t.Context(), gc))

		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: gc,
		})

		_, err = store.CreateIdentity(t.Context(), Identity{
			Name:     "acme-bob",
			Host:     "github.com",
			Account:  "bob",
			GitName:  "Bob Acme",
			GitEmail: "bob@acme.example",
		})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), Identity{
			Name:     "ghe-acme",
			Host:     "enterprise.internal",
			Account:  "corp-bob",
			GitName:  "Corp Different Name",
			GitEmail: "corp@enterprise.example",
		})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), Identity{
			Name:    "repo-override",
			Host:    "github.com",
			Account: "carol",
		})
		require.NoError(t, err)

		// Bind same owner name on two different hosts with different Git attribution: allowed because hosts differ.
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "acme-bob",
			Host:     "github.com",
			Kind:     ScopeOwner,
			Path:     "AcMe",
		}))
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "ghe-acme",
			Host:     "enterprise.internal",
			Kind:     ScopeOwner,
			Path:     "acme",
		}))

		// Only credentials/owners/<host>.gitconfig files exist; plain <host>.gitconfig is NOT created for owner-only hosts.
		_, err = os.Stat(store.CredentialOwnerPath("github.com"))
		require.NoError(t, err)
		_, err = os.Stat(store.CredentialPath("github.com"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(store.IdentityAttributionPath("acme-bob"))
		require.NoError(t, err)

		// Verify live Git matching on mixed-case host/owner URL, explicit :443 URL, other-org, and repo-override.
		acmeRepo := filepath.Join(tmp, "acme-app")
		port443Repo := filepath.Join(tmp, "acme-443")
		otherRepo := filepath.Join(tmp, "other-app")
		overrideRepo := filepath.Join(tmp, "acme-override")
		for _, tc := range []struct {
			dir string
			url string
		}{
			{acmeRepo, "https://GitHub.com/AcMe/app.git"},
			{port443Repo, "https://github.com:443/acme/app.git"},
			{otherRepo, "https://github.com/other-org/app.git"},
			{overrideRepo, "https://github.com/acme/special.git"},
		} {
			require.NoError(t, os.MkdirAll(tc.dir, 0o755))
			runGit(t, gitPath, tc.dir, "init", "-q")
			runGit(t, gitPath, tc.dir, "remote", "add", "origin", tc.url)
		}
		// Add a pushurl on otherRepo pointing at acme: RepoHTTPSRemoteOwners must ignore pushurl to match Git hasconfig:remote.*.url:.
		runGit(t, gitPath, otherRepo, "remote", "set-url", "--push", "origin", "https://github.com/acme/push-only.git")
		otherOwners, err := RepoHTTPSRemoteOwners(t.Context(), gc, otherRepo, "github.com")
		require.NoError(t, err)
		assert.Equal(t, []string{"other-org"}, otherOwners)

		// Bind overrideRepo explicitly to repo-override: must beat owner binding in Git.
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "repo-override",
			Host:     "github.com",
			Kind:     ScopeRepository,
			Path:     filepath.Join(overrideRepo, ".git"),
		}))

		// Owner-bound repos get useHttpPath = true, scoped [user] attribution,
		// and clear any pre-existing global credential.<host>.username with empty username =.
		for _, dir := range []string{acmeRepo, port443Repo} {
			assert.Equal(t, "true", gitConfigGet(t, gitPath, dir, "credential.https://github.com.useHttpPath"))
			assert.Equal(t, "Bob Acme", gitConfigGet(t, gitPath, dir, "user.name"))
			assert.Equal(t, "", gitConfigGet(t, gitPath, dir, "credential.https://github.com.username"))
		}

		// Clearing Git attribution removes identities/attribution/acme-bob.gitconfig and reverts user.name in acmeRepo.
		_, err = store.UpdateIdentity(t.Context(), "acme-bob", func(id *Identity) error {
			id.GitName = ""
			id.GitEmail = ""
			return nil
		})
		require.NoError(t, err)
		_, err = os.Stat(store.IdentityAttributionPath("acme-bob"))
		require.ErrorIs(t, err, os.ErrNotExist)
		nameCmd := exec.Command(gitPath, "config", "--get", "user.name")
		nameCmd.Dir = acmeRepo
		_, nameErr := nameCmd.CombinedOutput()
		require.Error(t, nameErr)

		assert.Equal(t, "carol", gitConfigGet(t, gitPath, overrideRepo, "credential.https://github.com.username"))

		// Unbound other-org repo keeps its pre-existing global username and must not inherit useHttpPath.
		assert.Equal(t, "alice", gitConfigGet(t, gitPath, otherRepo, "credential.https://github.com.username"))
		cmd := exec.Command(gitPath, "config", "--get", "credential.https://github.com.useHttpPath")
		cmd.Dir = otherRepo
		_, getErr := cmd.CombinedOutput()
		require.Error(t, getErr)

		// Unsetting owner binding prunes credentials/owners/github.com.gitconfig while keeping github.com.gitconfig for repo-override.
		removed, err := store.UnsetBinding(t.Context(), ScopeOwner, "ACME", "github.com")
		require.NoError(t, err)
		require.Len(t, removed, 1)
		assert.Equal(t, "acme", removed[0].Path)
		_, err = os.Stat(store.CredentialOwnerPath("github.com"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(store.CredentialPath("github.com"))
		require.NoError(t, err)

		// Reset removes remaining credentials/owners/enterprise.internal.gitconfig and identities/attribution/ too.
		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.Contains(t, res.RemovedCredentials, "owners/enterprise.internal.gitconfig")
		assert.Contains(t, res.RemovedAttributionFiles, "ghe-acme")
		_, err = os.Stat(store.CredentialOwnerPath("enterprise.internal"))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(store.IdentityAttributionPath("ghe-acme"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("InspectReset detects orphaned attribution configs and Reset removes them", func(t *testing.T) {
		store, _, _ := newIsolatedTestStore(t)
		attrPath := store.IdentityAttributionPath("orphan")
		require.NoError(t, os.MkdirAll(filepath.Dir(attrPath), 0o700))
		require.NoError(t, os.WriteFile(attrPath, []byte("[user]\n\tname = Orphan\n"), 0o600))

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.True(t, inspect.HasAnything())
		assert.Equal(t, []string{"orphan"}, inspect.AttributionFiles)

		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.True(t, res.AnythingRemoved())
		assert.Equal(t, []string{"orphan"}, res.RemovedAttributionFiles)
		_, err = os.Stat(attrPath)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("parent directory symlink guards protect outside files during InspectReset, Reset, and DeleteIdentity", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix symlink privileges")
		}
		store, tmp, _ := newIsolatedTestStore(t)
		outsideAttr := filepath.Join(tmp, "outside-attr")
		outsideOwners := filepath.Join(tmp, "outside-owners")
		require.NoError(t, os.MkdirAll(outsideAttr, 0o700))
		require.NoError(t, os.MkdirAll(outsideOwners, 0o700))
		victimAttr := filepath.Join(outsideAttr, "bob.gitconfig")
		victimOwner := filepath.Join(outsideOwners, "github.com.gitconfig")
		require.NoError(t, os.WriteFile(victimAttr, []byte("keep-attr"), 0o600))
		require.NoError(t, os.WriteFile(victimOwner, []byte("keep-owner"), 0o600))

		idDir := filepath.Join(store.ConfigDir(), identitiesSubdir)
		credDir := filepath.Join(store.ConfigDir(), credentialsSubdir)
		require.NoError(t, os.MkdirAll(idDir, 0o700))
		require.NoError(t, os.MkdirAll(credDir, 0o700))
		require.NoError(t, os.Symlink(outsideAttr, filepath.Join(idDir, attributionSubdir)))
		require.NoError(t, os.Symlink(outsideOwners, filepath.Join(credDir, ownersSubdir)))

		// Create a real identity without attribution so DeleteIdentity runs without traversing attribution symlink.
		_, err := store.CreateIdentity(t.Context(), Identity{Name: "bob", Host: "github.com", Account: "bob"})
		require.Error(t, err, "CreateIdentity must refuse symlinked attribution directory")

		// Even if identities/bob.gitconfig already exists, DeleteIdentity and Reset must never delete outside victims.
		require.NoError(t, os.WriteFile(store.IdentityPath("bob"), renderIdentityConfig(Identity{Name: "bob", Host: "github.com", Account: "bob"}), 0o600))
		_, _, err = store.DeleteIdentity(t.Context(), "bob")
		require.NoError(t, err)

		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.Empty(t, inspect.AttributionFiles)
		assert.Empty(t, inspect.CredentialFiles)

		_, err = store.Reset(t.Context())
		require.NoError(t, err)

		gotAttr, err := os.ReadFile(victimAttr)
		require.NoError(t, err)
		assert.Equal(t, "keep-attr", string(gotAttr))
		gotOwner, err := os.ReadFile(victimOwner)
		require.NoError(t, err)
		assert.Equal(t, "keep-owner", string(gotOwner))
	})

	t.Run("DeleteIdentity rolls back identity file when attribution removal fails", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permission-based rollback test requires non-root Unix")
		}
		store, _, _ := newIsolatedTestStore(t)
		_, err := store.CreateIdentity(t.Context(), Identity{
			Name:     "bob",
			Host:     "github.com",
			Account:  "bob",
			GitName:  "Bob Acme",
			GitEmail: "bob@acme.example",
		})
		require.NoError(t, err)
		attrDir := filepath.Dir(store.IdentityAttributionPath("bob"))
		require.NoError(t, os.Chmod(attrDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(attrDir, 0o700) })

		_, _, err = store.DeleteIdentity(t.Context(), "bob")
		require.Error(t, err)
		// Identity file must be restored after rollback.
		got, getErr := store.GetIdentity("bob")
		require.NoError(t, getErr)
		assert.Equal(t, "bob", got.Account)
	})
}

func TestSSHHostStorageScopedRenderingAndInspect(t *testing.T) {
	t.Run("ValidateSSHHost accepts valid aliases and rejects flags, whitespace, and shell chars", func(t *testing.T) {
		for _, valid := range []string{
			"github-work",
			"gh.corp_1",
			"A1",
			strings.Repeat("a", 255),
		} {
			require.NoError(t, ValidateSSHHost(valid), valid)
		}
		for _, invalid := range []string{
			"",
			"-oProxyCommand=evil",
			" github-work",
			"github-work ",
			"git@github.com",
			"github.com:22",
			"github/work",
			`github\work`,
			"github;id",
			"github$(id)",
			"github`id`",
			"github\nwork",
			strings.Repeat("a", 256),
		} {
			require.Error(t, ValidateSSHHost(invalid), "expected invalid SSHHost %q", invalid)
		}
	})

	t.Run("renderSSHConfig and renderAuthConfig scope credentials/ssh.gitconfig strictly inside includeIf", func(t *testing.T) {
		unixSSH := string(renderSSHConfig(false, "/usr/local/bin/gh"))
		assert.Contains(t, unixSSH, "[core]\n\tsshCommand = \"'/usr/local/bin/gh' auth git-ssh\"\n")
		assert.Contains(t, unixSSH, "[ssh]\n\tvariant = \"ssh\"\n")

		winSSH := string(renderSSHConfig(true, `C:\Program Files\GitHub CLI\gh.exe`))
		assert.Contains(t, winSSH, `sshCommand = "'C:/Program Files/GitHub CLI/gh.exe' auth git-ssh"`)

		bindings := []Binding{
			{Identity: "https-only", Host: "github.com", Kind: ScopeRepository, Path: "/work/https/.git"},
			{Identity: "ssh-repo", Host: "github.com", Kind: ScopeRepository, Path: "/work/ssh/.git"},
			{Identity: "ssh-owner", Host: "github.com", Kind: ScopeOwner, Path: "acme"},
			{Identity: "https-owner", Host: "github.com", Kind: ScopeOwner, Path: "plain"},
		}
		ids := map[string]Identity{
			"https-only":  {Name: "https-only", Host: "github.com", Account: "alice"},
			"ssh-repo":    {Name: "ssh-repo", Host: "github.com", Account: "bob", SSHHost: "github-work"},
			"ssh-owner":   {Name: "ssh-owner", Host: "github.com", Account: "bob", SSHHost: "github-work"},
			"https-owner": {Name: "https-owner", Host: "github.com", Account: "carol"},
		}
		rendered := string(renderAuthConfig(
			false,
			bindings,
			func(host string) string { return "/cfg/credentials/" + host + ".gitconfig" },
			func(host string) string { return "/cfg/credentials/owners/" + host + ".gitconfig" },
			func(name string) string { return "/cfg/identities/" + name + ".gitconfig" },
			func(name string) string { return "/cfg/identities/attribution/" + name + ".gitconfig" },
			"/cfg/credentials/ssh/config.gitconfig",
			func(name string) (Identity, bool) { id, ok := ids[name]; return id, ok },
		))

		assert.NotContains(t, rendered, "[core]")
		assert.NotContains(t, rendered, "sshCommand")
		// ssh-owner emits SSH hasconfig patterns including github-work, git+ssh, leading slash, and ssh.github.com:443.
		assert.Contains(t, rendered, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("github.com")+":"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("github.com")+":/"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:"+asciiCaseInsensitiveGlob("github.com")+":"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:git+ssh://*@"+asciiCaseInsensitiveGlob("github.com")+"/"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("github-work")+":"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:ssh://*@"+asciiCaseInsensitiveGlob("ssh.github.com")+":443/"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("ssh.github.com")+":"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, rendered, "hasconfig:remote.*.url:ssh://*@"+asciiCaseInsensitiveGlob("ssh.github.com")+"/"+asciiCaseInsensitiveGlob("acme")+"/**")
		// Tenancy host emits ssh.<tenant>.ghe.com SCP, port-less, and :443 patterns.
		tenancyPatterns := ownerSSHIncludePatterns("corp.ghe.com", "acme", "ghe-work")
		assert.Contains(t, tenancyPatterns, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("ssh.corp.ghe.com")+":"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, tenancyPatterns, "hasconfig:remote.*.url:ssh://*@"+asciiCaseInsensitiveGlob("ssh.corp.ghe.com")+"/"+asciiCaseInsensitiveGlob("acme")+"/**")
		assert.Contains(t, tenancyPatterns, "hasconfig:remote.*.url:ssh://*@"+asciiCaseInsensitiveGlob("ssh.corp.ghe.com")+":443/"+asciiCaseInsensitiveGlob("acme")+"/**")
		// https-owner must NOT emit SSH hasconfig patterns.
		assert.NotContains(t, rendered, "hasconfig:remote.*.url:*@"+asciiCaseInsensitiveGlob("github.com")+":"+asciiCaseInsensitiveGlob("plain")+"/**")
		// https-only repo block must NOT include credentials/ssh/config.gitconfig.
		httpsBlockStart := indexOf(t, rendered, `[includeIf "gitdir:/work/https/.git"]`)
		sshBlockStart := indexOf(t, rendered, `[includeIf "gitdir:/work/ssh/.git"]`)
		assert.NotContains(t, rendered[httpsBlockStart:sshBlockStart], "credentials/ssh/config.gitconfig")
		assert.Contains(t, rendered[sshBlockStart:], `path = "/cfg/credentials/ssh/config.gitconfig"`)
	})

	t.Run("Store lifecycle writes, updates via UpdateIdentity, prunes, and resets credentials/ssh.gitconfig", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)

		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "gh-config")
		globalGitCfg := filepath.Join(tmp, "global.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalGitCfg)

		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		store := NewStore(StoreOptions{
			ConfigDir: cfgDir,
			GhPath:    "/usr/local/bin/gh",
			GitClient: gc,
		})

		repoDir := filepath.Join(tmp, "ssh-repo")
		unboundDir := filepath.Join(tmp, "unbound-repo")
		for _, d := range []string{repoDir, unboundDir} {
			require.NoError(t, os.MkdirAll(d, 0o755))
			runGit(t, gitPath, d, "init", "-q")
		}

		// Create identity without SSHHost and bind repoDir: credentials/ssh.gitconfig must NOT exist.
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work", Host: "github.com", Account: "bob"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), Binding{
			Identity: "work",
			Host:     "github.com",
			Kind:     ScopeRepository,
			Path:     filepath.Join(repoDir, ".git"),
		}))
		_, err = os.Stat(store.SSHConfigPath())
		require.ErrorIs(t, err, os.ErrNotExist)

		// Adding SSHHost via UpdateIdentity atomically writes credentials/ssh.gitconfig and updates auth.gitconfig.
		updated, err := store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
			id.SSHHost = "github-work"
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, "github-work", updated.SSHHost)
		_, err = os.Stat(store.SSHConfigPath())
		require.NoError(t, err)

		// Live Git sees core.sshCommand and ssh.variant ONLY inside repoDir, NEVER inside unboundDir!
		assert.Equal(t, `'/usr/local/bin/gh' auth git-ssh`, gitConfigGet(t, gitPath, repoDir, "core.sshCommand"))
		assert.Equal(t, "ssh", gitConfigGet(t, gitPath, repoDir, "ssh.variant"))
		cmdUnbound := exec.Command(gitPath, "config", "--get", "core.sshCommand")
		cmdUnbound.Dir = unboundDir
		_, unboundErr := cmdUnbound.CombinedOutput()
		require.Error(t, unboundErr, "unbound repo must never receive core.sshCommand")

		// Verify FindSSHHostCollisions flags different account/host sharing same alias, allows same (host, account).
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work-email2", Host: "github.com", Account: "bob", SSHHost: "github-work"})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "other-acct", Host: "github.com", Account: "carol", SSHHost: "GitHub-Work"})
		require.NoError(t, err)
		collisions, err := store.FindSSHHostCollisions(updated)
		require.NoError(t, err)
		require.Len(t, collisions, 1)
		assert.Equal(t, "other-acct", collisions[0].Name)

		// Clearing SSHHost via UpdateIdentity prunes credentials/ssh.gitconfig and removes it from auth.gitconfig.
		cleared, err := store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
			id.SSHHost = ""
			return nil
		})
		require.NoError(t, err)
		assert.Empty(t, cleared.SSHHost)
		_, err = os.Stat(store.SSHConfigPath())
		require.ErrorIs(t, err, os.ErrNotExist)
		cmdAfterClear := exec.Command(gitPath, "config", "--get", "core.sshCommand")
		cmdAfterClear.Dir = repoDir
		_, clearErr := cmdAfterClear.CombinedOutput()
		require.Error(t, clearErr)

		// Re-enable SSHHost and verify InspectReset + Reset detect and remove credentials/ssh.gitconfig.
		_, err = store.UpdateIdentity(t.Context(), "work", func(id *Identity) error {
			id.SSHHost = "github-work"
			return nil
		})
		require.NoError(t, err)
		inspect, err := store.InspectReset(t.Context())
		require.NoError(t, err)
		assert.Contains(t, inspect.CredentialFiles, "ssh/config.gitconfig")
		res, err := store.Reset(t.Context())
		require.NoError(t, err)
		assert.Contains(t, res.RemovedCredentials, "ssh/config.gitconfig")
		_, err = os.Stat(store.SSHConfigPath())
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("RepoSSHRemoteOwners rejects non-default SSH ports and accepts :22 and ssh.<host>:443", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "ports")
		require.NoError(t, os.MkdirAll(repoDir, 0o755))
		runGit(t, gitPath, repoDir, "init", "-q")
		runGit(t, gitPath, repoDir, "remote", "add", "ok-22", "ssh://git@github.com:22/owner22/app.git")
		runGit(t, gitPath, repoDir, "remote", "add", "ok-443", "ssh://git@ssh.github.com:443/owner443/app.git")
		runGit(t, gitPath, repoDir, "remote", "add", "ok-ssh-scp", "git@ssh.github.com:ownerscp/app.git")
		runGit(t, gitPath, repoDir, "remote", "add", "bad-2222", "ssh://git@github.com:2222/bad2222/app.git")
		runGit(t, gitPath, repoDir, "remote", "add", "bad-443", "ssh://git@github.com:443/bad443/app.git")

		gc := &git.Client{GitPath: gitPath}
		owners, err := RepoSSHRemoteOwners(t.Context(), gc, repoDir, "github.com", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"owner22", "owner443", "ownerscp"}, owners)
	})

	t.Run("SSH owner matching isolates each binding's own SSHHost alias in ScopeProvider and Explain", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		ctx := t.Context()

		store, tmp, _ := newIsolatedTestStore(t)
		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		cfg, _ := config.NewIsolatedTestConfig(t, "")
		_, err = cfg.Authentication().Login("github.com", "alice", "ALICE_TOK", "ssh", false)
		require.NoError(t, err)
		_, err = cfg.Authentication().Login("github.com", "bob", "BOB_TOK", "ssh", false)
		require.NoError(t, err)
		require.NoError(t, cfg.Authentication().SwitchUser("github.com", "alice"))

		_, err = store.CreateIdentity(ctx, Identity{Name: "acme-work", Host: "github.com", Account: "bob", SSHHost: "github-work"})
		require.NoError(t, err)
		_, err = store.CreateIdentity(ctx, Identity{Name: "personal-home", Host: "github.com", Account: "alice", SSHHost: "github-home"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "acme-work", Host: "github.com", Kind: ScopeOwner, Path: "acme"}))
		require.NoError(t, store.SetBinding(ctx, Binding{Identity: "personal-home", Host: "github.com", Kind: ScopeOwner, Path: "personal"}))

		// Remote uses personal's alias (github-home) with acme's owner path: Git matches neither, so gh must match neither!
		mismatchRepo := filepath.Join(tmp, "mismatch-alias")
		require.NoError(t, os.MkdirAll(mismatchRepo, 0o755))
		runGit(t, gitPath, mismatchRepo, "init", "-q")
		runGit(t, gitPath, mismatchRepo, "remote", "add", "origin", "git@github-home:acme/app.git")

		spMismatch := NewScopeProvider(store, gc, func() (string, error) { return mismatchRepo, nil })
		_, matched, err := spMismatch.ResolveScope(ctx, "github.com")
		require.NoError(t, err)
		assert.False(t, matched, "acme binding must not match another binding's SSH alias (github-home)")

		report, err := Explain(ctx, ExplainOptions{
			Store:      store,
			AuthConfig: cfg.Authentication(),
			GitClient:  gc,
			Cwd:        func() (string, error) { return mismatchRepo, nil },
			Hostname:   "github.com",
			EnvLookup:  func(string) (string, bool) { return "", false },
			RepoRemoteHosts: func(ctx context.Context, client *git.Client, d string) ([]string, error) {
				return RepoRemoteHosts(ctx, client, d, mapSSHTranslator{})
			},
			DetectSSHRemotes: func(ctx context.Context, client *git.Client, d, h string) ([]SSHRemote, error) {
				return DetectSSHRemotes(ctx, client, d, h, mapSSHTranslator{})
			},
		})
		require.NoError(t, err)
		assert.Equal(t, ExplainLevelActiveAccount, report.Effective.Source)

		// Concurrent SSH-only change produces distinct before/after details in errIdentityChanged.
		sshChangeErr := errIdentityChanged("acme-work",
			Identity{Name: "acme-work", Host: "github.com", Account: "bob", SSHHost: "github-old"},
			Identity{Name: "acme-work", Host: "github.com", Account: "bob", SSHHost: "github-work"},
		)
		assert.ErrorIs(t, sshChangeErr, ErrIdentityChanged)
		assert.Contains(t, sshChangeErr.Error(), `ssh="github-old"`)
		assert.Contains(t, sshChangeErr.Error(), `ssh="github-work"`)

		// Matching the binding's OWN alias (github-work + acme) DOES match acme-work.
		matchRepo := filepath.Join(tmp, "match-alias")
		require.NoError(t, os.MkdirAll(matchRepo, 0o755))
		runGit(t, gitPath, matchRepo, "init", "-q")
		runGit(t, gitPath, matchRepo, "remote", "add", "origin", "git@github-work:acme/app.git")

		spMatch := NewScopeProvider(store, gc, func() (string, error) { return matchRepo, nil })
		m, matched, err := spMatch.ResolveScope(ctx, "github.com")
		require.NoError(t, err)
		require.True(t, matched)
		assert.Equal(t, "acme-work", m.Identity)
	})

	t.Run("FormatSSHCommandDisplay redacts env/unrecognized tokens and ParseUnderlyingSSHCommand validates prefixes and Windows escaped spaces", func(t *testing.T) {
		assert.Equal(t, "<configured command>", formatSSHCommandDisplayFor(false, "SSHPASS=topsecret ssh"))
		assert.Equal(t, "<configured command>", formatSSHCommandDisplayFor(false, "-oProxyCommand=bad"))
		assert.Equal(t, "<configured command>", formatSSHCommandDisplayFor(false, "/tmp/my-custom-wrapper --secret=abc"))
		assert.Equal(t, "ssh ...", formatSSHCommandDisplayFor(false, "/usr/bin/ssh -i /secret/key"))
		assert.Equal(t, "gh auth git-ssh", formatSSHCommandDisplayFor(false, `'/usr/local/bin/gh' auth git-ssh`))

		// Positional destination, dangling flag operand, and `--` are rejected.
		_, err := parseUnderlyingSSHCommandFor(false, "ssh git@evil.com")
		require.Error(t, err)
		_, err = parseUnderlyingSSHCommandFor(false, "ssh -i")
		require.Error(t, err)
		_, err = parseUnderlyingSSHCommandFor(false, "ssh -v --")
		require.Error(t, err)
		_, err = parseUnderlyingSSHCommandFor(false, "SSHPASS=secret ssh")
		require.Error(t, err)
		// Relative executable paths containing separators are rejected so untrusted checkouts cannot hijack cwd.
		_, err = parseUnderlyingSSHCommandFor(false, "./ssh -o BatchMode=yes")
		require.ErrorContains(t, err, "relative path")
		_, err = parseUnderlyingSSHCommandFor(false, "bin/ssh")
		require.ErrorContains(t, err, "relative path")
		_, err = parseUnderlyingSSHCommandFor(true, `.\ssh.exe`)
		require.ErrorContains(t, err, "relative path")
		// Known non-OpenSSH Plink executables are rejected.
		for _, plinkCmd := range []string{"plink", "plink.exe", "/usr/bin/plink", "tortoiseplink", "TortoisePlink.exe"} {
			_, err = parseUnderlyingSSHCommandFor(false, plinkCmd)
			require.ErrorContains(t, err, "unsupported", plinkCmd)
		}
		_, err = parseUnderlyingSSHCommandFor(true, `C:\PuTTY\PLINK.EXE`)
		require.ErrorContains(t, err, "unsupported")

		// Windows backslash-escaped spaces are preserved cleanly.
		toks, err := parseUnderlyingSSHCommandFor(true, `C:/Program\ Files/OpenSSH/ssh.exe -o BatchMode=yes`)
		require.NoError(t, err)
		assert.Equal(t, []string{"C:/Program Files/OpenSSH/ssh.exe", "-o", "BatchMode=yes"}, toks)
	})

	t.Run("commitBindingsLocked relocates global include past trailing core.sshCommand and fails closed on unreadable retained identity", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		store, tmp, globalGitCfg := newIsolatedTestStore(t)
		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		store.gitClient = gc

		repo1 := filepath.Join(tmp, "repo1")
		repo2 := filepath.Join(tmp, "repo2")
		for _, r := range []string{repo1, repo2} {
			require.NoError(t, os.MkdirAll(r, 0o755))
			runGit(t, gitPath, r, "init", "-q")
		}
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work1", Host: "github.com", Account: "bob", SSHHost: "github-work"})
		require.NoError(t, err)
		_, err = store.CreateIdentity(t.Context(), Identity{Name: "work2", Host: "github.com", Account: "alice"})
		require.NoError(t, err)
		require.NoError(t, store.SetBinding(t.Context(), Binding{Identity: "work1", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(repo1, ".git")}))

		// Append trailing core.sshCommand AFTER auth.gitconfig in global config; next commit must relocate auth.gitconfig past it.
		existingGlobal, err := os.ReadFile(globalGitCfg)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(globalGitCfg, append(existingGlobal, []byte("\n[core]\n\tsshCommand = ssh -o BatchMode=yes\n")...), 0o600))
		require.NoError(t, store.SetBinding(t.Context(), Binding{Identity: "work2", Host: "github.com", Kind: ScopeRepository, Path: filepath.Join(repo2, ".git")}))
		assert.Equal(t, `'/usr/local/bin/gh' auth git-ssh`, gitConfigGet(t, gitPath, repo1, "core.sshCommand"))

		// Corrupt retained identity work1 and attempt to unset work2: must fail closed and preserve credentials/ssh/config.gitconfig!
		require.NoError(t, os.WriteFile(store.IdentityPath("work1"), []byte("[broken\n"), 0o600))
		_, err = store.UnsetBinding(t.Context(), ScopeRepository, filepath.Join(repo2, ".git"), "github.com")
		require.Error(t, err)
		_, statErr := os.Stat(store.SSHConfigPath())
		require.NoError(t, statErr, "credentials/ssh/config.gitconfig must not be dropped when a retained identity is unreadable")

		// Unsetting the broken binding itself (work1) succeeds because work1 is removed from next.
		_, err = store.UnsetBinding(t.Context(), ScopeRepository, filepath.Join(repo1, ".git"), "github.com")
		require.NoError(t, err)
	})

	t.Run("InspectSSHConfig detects blocking overrides and validates underlying core.sshCommand", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		t.Setenv("GIT_SSH_COMMAND", "")
		t.Setenv("GIT_SSH_VARIANT", "")

		store, tmp, globalGitCfg := newIsolatedTestStore(t)
		gc := &git.Client{GitPath: gitPath, GhPath: "/usr/local/bin/gh"}
		repoDir := filepath.Join(tmp, "repo")
		require.NoError(t, os.MkdirAll(repoDir, 0o755))
		runGit(t, gitPath, repoDir, "init", "-q")

		// Compatible global core.sshCommand (no shell metachars) passes cleanly.
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[core]\n\tsshCommand = ssh -o BatchMode=yes\n"), 0o600))
		rep, err := InspectSSHConfig(t.Context(), store, gc, InspectSSHOptions{ScopeDirs: []string{repoDir}, EnvLookup: os.LookupEnv})
		require.NoError(t, err)
		assert.True(t, rep.Clean())

		// Shell expression in global core.sshCommand is blocked and sanitized.
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[core]\n\tsshCommand = ssh -i /secret/key && echo leaked\n"), 0o600))
		rep, err = InspectSSHConfig(t.Context(), store, gc, InspectSSHOptions{ScopeDirs: []string{repoDir}, EnvLookup: os.LookupEnv})
		require.NoError(t, err)
		require.Len(t, rep.Blocking, 1)
		assert.Equal(t, "<shell command>", rep.Blocking[0].Value)
		assert.NotContains(t, rep.Blocking[0].Value, "/secret/key")

		// Recursive gh auth git-ssh in global core.sshCommand is blocked.
		require.NoError(t, os.WriteFile(globalGitCfg, []byte("[core]\n\tsshCommand = gh auth git-ssh\n"), 0o600))
		rep, err = InspectSSHConfig(t.Context(), store, gc, InspectSSHOptions{ScopeDirs: []string{repoDir}, EnvLookup: os.LookupEnv})
		require.NoError(t, err)
		require.Len(t, rep.Blocking, 1)
		assert.Contains(t, rep.Blocking[0].Reason, "recursively")

		// Local core.sshCommand and unsupported ssh.variant are blocked, while GIT_SSH_COMMAND env override is caught.
		require.NoError(t, os.WriteFile(globalGitCfg, []byte(""), 0o600))
		runGit(t, gitPath, repoDir, "config", "--local", "core.sshCommand", "ssh -i /local/secret")
		runGit(t, gitPath, repoDir, "config", "--local", "ssh.variant", "plink")
		rep, err = InspectSSHConfig(t.Context(), store, gc, InspectSSHOptions{
			ScopeDirs: []string{repoDir},
			EnvLookup: func(k string) (string, bool) {
				if k == "GIT_SSH_COMMAND" {
					return "ssh -i /env/secret", true
				}
				return "", false
			},
		})
		require.NoError(t, err)
		require.Len(t, rep.Blocking, 3)
		for _, issue := range rep.Blocking {
			assert.NotContains(t, issue.Value, "/local/secret")
			assert.NotContains(t, issue.Value, "/env/secret")
		}
	})
}
