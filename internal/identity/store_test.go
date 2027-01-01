package identity

import (
	"bytes"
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
	"github.com/cli/cli/v2/internal/run"
	gitconfig "github.com/go-git/go-git/v5/plumbing/format/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidationAndGistHost(t *testing.T) {
	t.Run("ValidateName", func(t *testing.T) {
		for _, valid := range []string{"work", "personal-1", "a_b.c", "0work", "WorkAccount", "alice@corp.com", "alice+work@corp.com", "a@@b++"} {
			require.NoError(t, ValidateName(valid), "expected %q valid", valid)
		}
		for _, invalid := range []string{"", ".hidden", "-dash", "@alice", "+alice", "a/b", `a\b`, "a..b", "has space", "CON", "nul.txt", "COM1", "lpt9.cfg", "bad\nline", "álîçé", strings.Repeat("a", maxIdentityNameLen+1)} {
			require.Error(t, ValidateName(invalid), "expected %q invalid", invalid)
		}
	})

	t.Run("NormalizeHost", func(t *testing.T) {
		for input, expected := range map[string]string{
			"GitHub.COM":          "github.com",
			"garage.github.com":   "github.com",
			"api.tenant.ghe.com":  "tenant.ghe.com",
			"api.ghe.internal":    "api.ghe.internal",
			"team_host.internal":  "team_host.internal",
			"Gist.GitHub.Com":     "gist.github.com",
			"gist.tenant.ghe.com": "gist.tenant.ghe.com",
		} {
			got, err := NormalizeHost(input)
			require.NoError(t, err)
			assert.Equal(t, expected, got)
		}
		trimmed, err := NormalizeHost(" garage.github.com ")
		require.NoError(t, err)
		assert.Equal(t, "github.com", trimmed)
		for _, invalid := range []string{"", " ", "github.com/foo", "github.com:443", ".github.com", "a..b", "bad*host", "bad#host", "bad%host", "host.", "host\nname"} {
			_, err := NormalizeHost(invalid)
			require.Error(t, err, "expected %q invalid", invalid)
		}
	})

	t.Run("ValidateAccount", func(t *testing.T) {
		for _, valid := range []string{"alice-work", "_emu_user", "-leading", "trailing-", "two--hyphens", strings.Repeat("a", 100)} {
			require.NoError(t, ValidateAccount(valid))
		}
		for _, invalid := range []string{"", " alice", "alice ", "bad user", "bad\nuser", "alice@example.com", "alice.name", "alice+work", "álîçé"} {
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

func TestPlatformFormatting(t *testing.T) {
	t.Run("includeIf directive", func(t *testing.T) {
		assert.Equal(t, gitDirCondition+"/work/**/.git", formatIncludeIfDirective("/work/**/.git"))
	})

	t.Run("helper command quoting", func(t *testing.T) {
		assert.Equal(t, "!'/usr/local/bin/gh' auth git-credential", git.CredentialHelperCommand("/usr/local/bin/gh"))
		assert.Equal(t, `!'/opt/o'\''connor/gh' auth git-credential`, git.CredentialHelperCommand("/opt/o'connor/gh"))
	})

	t.Run("path normalization and matching", func(t *testing.T) {
		root := t.TempDir()
		assert.True(t, pathsEqual(root, root+string(filepath.Separator)))
		assert.True(t, pathIsWithin(filepath.Join(root, "team", "app"), root))
		assert.False(t, pathIsWithin(root+"space", root))
	})

	t.Run("validateGitDirPath", func(t *testing.T) {
		require.NoError(t, validateGitDirPath("/Users/alice/work"))
		require.Error(t, validateGitDirPath("/Users/alice/w*rk"))
		require.Error(t, validateGitDirPath("/Users/alice/w?rk"))
		require.Error(t, validateGitDirPath("/Users/alice/[work]"))
		require.Error(t, validateGitDirPath("/Users/alice/bad\tdir"))
		require.Error(t, validateGitDirPath("/Users/alice/bad\x01dir"))
		require.Error(t, validateGitDirPath("/Users/alice/bad\x7fdir"))

	})

	t.Run("managed codec round trips with real Git", func(t *testing.T) {
		git.IsolateConfig(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		subsection := `a\b"c`
		values := []string{"", `back\slash`, `a"quote`, "tab\there", "new\nline", " #; ", "café", ""}
		options := make(gitconfig.Options, 0, len(values))
		for _, value := range values {
			options = append(options, &gitconfig.Option{Key: "value", Value: value})
		}
		data, err := encodeManagedConfig(&gitconfig.Config{Sections: gitconfig.Sections{
			configSubsection("example", subsection, options),
		}})
		require.NoError(t, err)
		decoded, err := decodeManagedConfig(data)
		require.NoError(t, err)
		assert.Equal(t, values, decoded.Section("example").Subsection(subsection).OptionAll("value"))
		configPath := filepath.Join(t.TempDir(), "managed.gitconfig")
		require.NoError(t, os.WriteFile(configPath, data, 0o600))
		cmd := exec.Command(gitPath, "config", "--file", configPath, "--null", "--get-all", "example."+subsection+".value")
		out, err := cmd.Output()
		require.NoError(t, err)
		assert.Equal(t, values, strings.Split(string(bytes.TrimSuffix(out, []byte{0})), "\x00"))
		for _, invalid := range []string{"bad\rvalue", "bad\x00value", "bad\bvalue", "bad\x7fvalue"} {
			_, err := encodeManagedConfig(&gitconfig.Config{Sections: gitconfig.Sections{
				configSubsection("example", "safe", gitconfig.Options{{Key: "value", Value: invalid}}),
			}})
			require.ErrorContains(t, err, "control characters")
		}
	})

	t.Run("isGHHelperValue", func(t *testing.T) {
		assert.True(t, git.IsCredentialHelper("!'/usr/local/bin/gh' auth git-credential"))
		assert.True(t, git.IsCredentialHelper("!gh auth git-credential"))
		assert.False(t, git.IsCredentialHelper("!gh auth git-credential --help"))
		assert.False(t, git.IsCredentialHelper("!gh auth git-credential && evil"))
		assert.False(t, git.IsCredentialHelper("!gh auth git-credential;evil"))
		assert.False(t, git.IsCredentialHelper("!gh auth git-credential # note"))
		assert.False(t, git.IsCredentialHelper("!gh auth git-credential $(id)"))
		assert.False(t, git.IsCredentialHelper("osxkeychain"))
		assert.False(t, git.IsCredentialHelper("manager"))
		assert.False(t, git.IsCredentialHelper("!git-credential-store"))
	})

	t.Run("renderAuthConfig orders shallowest dir -> deepest dir -> repo and has no unscoped credentials", func(t *testing.T) {
		bindings := []Binding{
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
		}
		data, err := renderAuthConfig(

			bindings,
			func(host string) string { return "/cfg/credentials/" + host + ".gitconfig" },
			func(name string) string { return "/cfg/identities/" + name + ".gitconfig" },
		)
		require.NoError(t, err)
		rendered := string(data)
		assert.NotContains(t, rendered, "[credential")
		assert.NotContains(t, rendered, "--identity")

		idxRoot := indexOf(t, rendered, "directory = /work\n")
		idxDeep := indexOf(t, rendered, "directory = /work/team\n")
		idxRepo := indexOf(t, rendered, "repository = /work/team/app/.git\n")
		assert.Less(t, idxRoot, idxDeep)
		assert.Less(t, idxDeep, idxRepo)

		parsed, err := parseAuthConfigBindings([]byte(rendered))
		require.NoError(t, err)
		assert.Equal(t, []Binding{
			{Identity: "root-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work"},
			{Identity: "deep-id", Host: "github.com", Kind: ScopeDirectory, Path: "/work/team"},
			{Identity: "repo-id", Host: "github.com", Kind: ScopeRepository, Path: "/work/team/app/.git"},
		}, parsed)
	})

	t.Run("renderCredentialConfig uses plain gh auth git-credential without --identity", func(t *testing.T) {
		data, err := renderCredentialConfig("github.com", "/usr/local/bin/gh")
		require.NoError(t, err)
		unixCred := string(data)
		assert.Contains(t, unixCred, `[credential "https://github.com"]`)
		assert.Contains(t, unixCred, `[credential "https://gist.github.com"]`)
		decoded, err := decodeManagedConfig(data)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "!'/usr/local/bin/gh' auth git-credential"}, decoded.Section("credential").Subsection("https://github.com").OptionAll("helper"))
		assert.NotContains(t, unixCred, "--identity")

		ghesData, err := renderCredentialConfig("ghe.internal", "/usr/local/bin/gh")
		require.NoError(t, err)
		ghesCred := string(ghesData)
		assert.Contains(t, ghesCred, `[credential "https://ghe.internal"]`)
		assert.NotContains(t, ghesCred, "gist.ghe.internal")
		decoded, err = decodeManagedConfig(ghesData)
		require.NoError(t, err)
		assert.Equal(t, []string{"", git.CredentialHelperCommand("/usr/local/bin/gh")}, decoded.Section("credential").Subsection("https://ghe.internal").OptionAll("helper"))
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

func TestStoreGlobalIncludeGitEdits(t *testing.T) {
	t.Run("Git quotes the owned include and exact removal preserves unrelated data", func(t *testing.T) {
		store, tmp, global := newIsolatedTestStore(t)
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		authPath := filepath.Join(tmp, "gh [meta]+(x)$", "auth.gitconfig")
		require.NoError(t, os.MkdirAll(filepath.Dir(authPath), 0o700))
		require.NoError(t, os.WriteFile(authPath, []byte("[alias]\n\towned = status\n"), 0o600))
		authPath, err = CanonicalizeFSPath(authPath)
		require.NoError(t, err)
		other := authPath + ".backup"
		require.NoError(t, os.WriteFile(filepath.FromSlash(other), []byte("[alias]\n\tother = status\n"), 0o600))
		require.NoError(t, os.WriteFile(global, []byte("# Unrelated comment stays byte-for-byte\r\n[alias]\r\n\tkept = status\r\n"), 0o600))
		runGit(t, gitPath, tmp, "config", "--file", global, "--add", "include.path", other)
		runGit(t, gitPath, tmp, "config", "--file", global, "--add", "credential.helper", "external-helper")
		before, err := os.ReadFile(global)
		require.NoError(t, err)
		_, err = store.updateGlobalInclude(t.Context(), authPath, true)
		require.NoError(t, err)
		added, err := os.ReadFile(global)
		require.NoError(t, err)
		assert.True(t, bytes.HasPrefix(added, before))
		assert.Greater(t, bytes.LastIndex(added, []byte(authPath)), bytes.Index(added, []byte("external-helper")))
		_, err = store.updateGlobalInclude(t.Context(), authPath, false)
		require.NoError(t, err)
		after, err := os.ReadFile(global)
		require.NoError(t, err)
		assert.Contains(t, string(after), "# Unrelated comment stays byte-for-byte")
		assert.Contains(t, string(after), "external-helper")
		assert.Equal(t, other, trimNewlines(runGit(t, gitPath, tmp, "config", "--file", global, "--get-all", "include.path")))
	})

	t.Run("failed Git addition leaves the real target unchanged and releases its lock", func(t *testing.T) {
		store, _, global := newIsolatedTestStore(t)
		original := []byte("# Keep this comment\n[alias]\n\tkept = status\n")
		require.NoError(t, os.WriteFile(global, original, 0o600))
		before, err := os.Stat(global)
		require.NoError(t, err)
		cs, restore := run.Stub()
		defer restore(t)
		cs.Register(`config --file .* --add include.path`, 1, "")
		err = store.rewriteGlobalConfigFileLocked(t.Context(), global, nil, store.AuthConfigPath(), true)
		require.ErrorContains(t, err, "adding owned global Git include")
		after, err := os.ReadFile(global)
		require.NoError(t, err)
		assert.Equal(t, original, after)
		info, err := os.Stat(global)
		require.NoError(t, err)
		assert.True(t, os.SameFile(before, info))
		_, err = os.Stat(global + ".lock")
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("a later global-file failure restores the earlier origin without losing its contents", func(t *testing.T) {
		git.IsolateConfig(t)
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		t.Setenv("USERPROFILE", tmp)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
		old, existed := os.LookupEnv("GIT_CONFIG_GLOBAL")
		require.NoError(t, os.Unsetenv("GIT_CONFIG_GLOBAL"))
		t.Cleanup(func() {
			if existed {
				require.NoError(t, os.Setenv("GIT_CONFIG_GLOBAL", old))
			} else {
				require.NoError(t, os.Unsetenv("GIT_CONFIG_GLOBAL"))
			}
		})
		gitPath, err := exec.LookPath("git")
		require.NoError(t, err)
		store := NewStore(StoreOptions{ConfigDir: filepath.Join(tmp, "gh"), GitClient: &git.Client{GitPath: gitPath}})
		authPath, err := CanonicalizeFSPath(store.AuthConfigPath())
		require.NoError(t, err)
		xdg := filepath.Join(tmp, "xdg", "git", "config")
		home := filepath.Join(tmp, ".gitconfig")
		require.NoError(t, os.MkdirAll(filepath.Dir(xdg), 0o700))
		require.NoError(t, os.WriteFile(xdg, []byte("# Preserve XDG comment\n[alias]\n\tunrelated = status\n"), 0o600))
		runGit(t, gitPath, tmp, "config", "--file", xdg, "--add", "include.path", authPath)
		homeBytes := []byte("# Preserve home comment\n[credential]\n\thelper = external-helper\n")
		require.NoError(t, os.WriteFile(home, homeBytes, 0o600))
		require.NoError(t, os.WriteFile(home+".lock", []byte("another Git writer"), 0o600))
		_, err = store.updateGlobalInclude(t.Context(), authPath, true)
		require.ErrorContains(t, err, ".lock already exists")
		xdgBytes, err := os.ReadFile(xdg)
		require.NoError(t, err)
		assert.Contains(t, string(xdgBytes), "# Preserve XDG comment")
		assert.Contains(t, string(xdgBytes), "unrelated = status")
		assert.Contains(t, string(xdgBytes), authPath)
		actualHome, err := os.ReadFile(home)
		require.NoError(t, err)
		assert.Equal(t, homeBytes, actualHome)
	})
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
