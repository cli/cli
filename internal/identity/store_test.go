package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/cli/cli/v2/git"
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

	t.Run("renderAuthConfig orders shallowest dir -> deepest dir -> repo and has no unscoped credentials", func(t *testing.T) {
		bindings := []Binding{
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
		}
		rendered := string(renderAuthConfig(
			false,
			bindings,
			func(host string) string { return "/cfg/credentials/" + host + ".gitconfig" },
			func(name string) string { return "/cfg/identities/" + name + ".gitconfig" },
		))
		assert.NotContains(t, rendered, "[credential")
		assert.NotContains(t, rendered, "--identity")

		idxRoot := indexOf(t, rendered, `directory = "/work"`)
		idxDeep := indexOf(t, rendered, `directory = "/work/team"`)
		idxRepo := indexOf(t, rendered, `repository = "/work/team/app/.git"`)
		assert.Less(t, idxRoot, idxDeep)
		assert.Less(t, idxDeep, idxRepo)

		parsed, err := parseAuthConfigBindings(false, []byte(rendered))
		require.NoError(t, err)
		assert.Equal(t, []Binding{
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
		}, parsed)
	})

	t.Run("renderCredentialConfig uses plain gh auth git-credential without --identity", func(t *testing.T) {
		unixCred := string(renderCredentialConfig(false, "github.com", "/usr/local/bin/gh"))
		assert.Contains(t, unixCred, `[credential "https://github.com"]`)
		assert.Contains(t, unixCred, `[credential "https://gist.github.com"]`)
		assert.Contains(t, unixCred, "\thelper =\n")
		assert.Contains(t, unixCred, `helper = "!'/usr/local/bin/gh' auth git-credential"`)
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
