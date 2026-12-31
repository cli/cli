package gitcredentials_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/pkg/cmd/auth/shared"
	"github.com/cli/cli/v2/pkg/cmd/auth/shared/contract"
	"github.com/cli/cli/v2/pkg/cmd/auth/shared/gitcredentials"
	"github.com/stretchr/testify/require"
)

func configureTestCredentialHelper(t *testing.T, key string) {
	t.Helper()

	gc := &git.Client{}
	cmd, err := gc.Command(context.Background(), "config", "--global", "--add", key, "test-helper")
	require.NoError(t, err)
	require.NoError(t, cmd.Run())
}

func TestHelperConfigContract(t *testing.T) {
	contract.HelperConfig{
		NewHelperConfig: func(t *testing.T) shared.HelperConfig {
			git.IsolateConfig(t)

			return &gitcredentials.HelperConfig{
				SelfExecutablePath: "/path/to/gh",
				GitClient:          &git.Client{},
			}
		},
		ConfigureHelper: func(t *testing.T, hostname string) {
			configureTestCredentialHelper(t, hostname)
		},
	}.Test(t)
}

// This is a whitebox test unlike the contract because although we don't use the exact configured command, it's
// important that it is exactly right since git uses it.
func TestSetsCorrectCommandInGitConfig(t *testing.T) {
	git.IsolateConfig(t)

	gc := &git.Client{}
	hc := &gitcredentials.HelperConfig{
		SelfExecutablePath: "/path/to/gh",
		GitClient:          gc,
	}
	require.NoError(t, hc.ConfigureOurs("github.com"))

	// Check that the correct command was set in the git config
	cmd, err := gc.Command(context.Background(), "config", "--get", "credential.https://github.com.helper")
	require.NoError(t, err)
	output, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, "!'/path/to/gh' auth git-credential\n", string(output))

	for _, tt := range []struct {
		name        string
		directory   string
		withoutBang bool
	}{
		{name: "apostrophe path executes correctly through Git", directory: "o'connor"},
		{name: "absolute helper without bang executes through Git", directory: "absolute", withoutBang: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Unix shell fixture; native Windows formatting has separate coverage")
			}
			git.IsolateConfig(t)
			root := t.TempDir()
			executable := filepath.Join(root, tt.directory, "gh")
			require.NoError(t, os.MkdirAll(filepath.Dir(executable), 0o700))
			require.NoError(t, os.WriteFile(executable, []byte("#!/bin/sh\n[ \"$1\" = auth ] && [ \"$2\" = git-credential ] && [ \"$3\" = get ] || exit 97\nprintf 'username=fixture\\npassword=synthetic-fixture\\n'\n"), 0o700))
			client := &git.Client{RepoDir: root}
			helper := gitcredentials.HelperConfig{SelfExecutablePath: executable, GitClient: client}
			require.NoError(t, helper.ConfigureOurs("example.invalid"))
			if tt.withoutBang {
				value := executable + " auth git-credential"
				command, err := client.Command(t.Context(), "config", "--global", "--replace-all", "credential.https://example.invalid.helper", value)
				require.NoError(t, err)
				require.NoError(t, command.Run())
				require.True(t, (gitcredentials.Helper{Cmd: value}).IsOurs())
			}
			client.Stdin = strings.NewReader("protocol=https\nhost=example.invalid\n\n")
			command, err := client.Command(t.Context(), "credential", "fill")
			require.NoError(t, err)
			credential, err := command.Output()
			require.NoError(t, err)
			require.Contains(t, string(credential), "username=fixture\n")
			require.Contains(t, string(credential), "password=synthetic-fixture\n")
		})
	}
}

func TestHelperIsOurs(t *testing.T) {
	tests := []struct {
		name           string
		cmd            string
		want           bool
		windowsOnly    bool
		nonWindowsOnly bool
	}{
		{
			name: "blank",
			cmd:  "",
			want: false,
		},
		{
			name: "invalid",
			cmd:  "!",
			want: false,
		},
		{
			name: "osxkeychain",
			cmd:  "osxkeychain",
			want: false,
		},
		{
			name: "looks like gh but isn't",
			cmd:  "gh auth",
			want: false,
		},
		{
			name: "ours",
			cmd:  "!/path/to/gh auth git-credential",
			want: true,
		},
		{name: "incomplete command", cmd: "!gh auth", want: false},
		{name: "custom shell command", cmd: "!gh auth git-credential; other", want: false},
		{name: "extra arguments", cmd: "!gh auth git-credential --identity custom", want: false},
		{name: "apostrophe in path", cmd: `!'/opt/o'\''connor/gh' auth git-credential`, want: true},
		{
			name:        "ours - Windows edition",
			cmd:         `!'C:\Program Files\GitHub CLI\gh.exe' auth git-credential`,
			want:        true,
			windowsOnly: true,
		},
		{
			name: "ours without bang, absolute path",
			cmd:  "/path/to/gh auth git-credential",
			want: true,
		},
		{name: "absolute helper with incomplete command", cmd: "/path/to/gh auth", want: false},
		{name: "absolute helper with shell chaining", cmd: "/path/to/gh auth git-credential; other", want: false},
		{name: "absolute helper with extra arguments", cmd: "/path/to/gh auth git-credential --identity custom", want: false},
		{name: "absolute helper with command substitution", cmd: "/path/to/gh auth git-credential $(other)", want: false},
		{
			name: "not ours without bang, relative path",
			cmd:  "path/to/gh auth git-credential",
			want: false,
		},
		{
			name:        "ours without bang, drive path on Windows",
			cmd:         "C:/path/to/gh.exe auth git-credential",
			want:        true,
			windowsOnly: true,
		},
		{
			name:           "not ours without bang, drive path on non-Windows",
			cmd:            "C:/path/to/gh.exe auth git-credential",
			want:           false,
			nonWindowsOnly: true,
		},
		{
			name:        "ours without bang, MSYS path on Windows",
			cmd:         "/c/path/to/gh.exe auth git-credential",
			want:        true,
			windowsOnly: true,
		},
		{
			// Git treats this as absolute on Windows, but we deliberately ignore it until we know it's really needed.
			name: "not ours without bang, drive relative path",
			cmd:  "C:gh.exe auth git-credential",
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.windowsOnly && runtime.GOOS != "windows" {
				t.Skip("skipping test on non-Windows platform")
			}
			if tt.nonWindowsOnly && runtime.GOOS == "windows" {
				t.Skip("skipping test on Windows platform")
			}

			h := gitcredentials.Helper{Cmd: tt.cmd}
			if got := h.IsOurs(); got != tt.want {
				t.Errorf("IsOurs() = %v, want %v", got, tt.want)
			}
		})
	}
}
