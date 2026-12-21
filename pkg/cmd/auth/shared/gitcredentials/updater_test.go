package gitcredentials_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/pkg/cmd/auth/shared/gitcredentials"
	"github.com/stretchr/testify/require"
)

func configureStoreCredentialHelper(t *testing.T) string {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")
	tmpCredentialsFile := filepath.Join(t.TempDir(), "credentials")

	gc := &git.Client{}
	cmd, err := gc.Command(context.Background(), "config", "--global", "--add", "credential.helper", fmt.Sprintf("store --file=%q", filepath.ToSlash(tmpCredentialsFile)))
	require.NoError(t, err)
	require.NoError(t, cmd.Run())
	return tmpCredentialsFile
}

func fillCredentials(t *testing.T, username string) string {
	t.Helper()
	gc := &git.Client{}
	fillCmd, err := gc.Command(context.Background(), "credential", "fill")
	require.NoError(t, err)

	fillCmd.Stdin = bytes.NewBufferString(heredoc.Docf(`
		protocol=https
		host=%s
		username=%s
	`, "github.com", username))

	b, err := fillCmd.Output()
	require.NoError(t, err)

	return string(b)
}

func TestUpdateAddsNewCredentials(t *testing.T) {
	// Given we have an isolated git config and we're using the built in store credential helper
	// https://git-scm.com/docs/git-credential-store
	git.IsolateConfig(t)
	credentialsFile := configureStoreCredentialHelper(t)
	require.NoError(t, os.WriteFile(credentialsFile, []byte("https://hubot:hubot-password@github.com\n"), 0600))

	// When we add new credentials
	u := &gitcredentials.Updater{
		GitClient: &git.Client{},
	}
	require.NoError(t, u.Update("github.com", "monalisa", "password"))

	// Then our credential description is successfully filled
	require.Equal(t, heredoc.Doc(`
protocol=https
host=github.com
username=monalisa
password=password
`), fillCredentials(t, "monalisa"))
	require.Contains(t, fillCredentials(t, "hubot"), "password=hubot-password\n")
}

func TestUpdateReplacesOldCredentials(t *testing.T) {
	// Given we have an isolated git config and we're using the built in store credential helper
	// https://git-scm.com/docs/git-credential-store
	// and we have existing credentials
	git.IsolateConfig(t)
	credentialsFile := configureStoreCredentialHelper(t)
	require.NoError(t, os.WriteFile(credentialsFile, []byte("https://hubot:hubot-password@github.com\n"), 0600))

	// When we replace old credentials
	u := &gitcredentials.Updater{
		GitClient: &git.Client{},
	}
	require.NoError(t, u.Update("github.com", "monalisa", "old-password"))
	require.NoError(t, u.Update("github.com", "monalisa", "new-password"))

	// Then our credential description is successfully filled
	require.Equal(t, heredoc.Doc(`
protocol=https
host=github.com
username=monalisa
password=new-password
`), fillCredentials(t, "monalisa"))
	require.Contains(t, fillCredentials(t, "hubot"), "password=hubot-password\n")
}

func TestRejectExisting(t *testing.T) {
	const credentials = "https://alice:alice-password@github.com\n" +
		"https://bob:bob-password@github.com\n" +
		"https://bob:enterprise-password@enterprise.example.com\n"
	tests := []struct {
		name        string
		username    string
		wantErr     string
		wantEntries []string
	}{
		{
			name:     "removes only the selected account on the selected host",
			username: "bob",
			wantEntries: []string{
				"https://alice:alice-password@github.com",
				"https://bob:enterprise-password@enterprise.example.com",
			},
		},
		{
			name:        "missing account preserves all credentials",
			username:    "hubot",
			wantEntries: strings.Fields(credentials),
		},
		{
			name:        "empty username does not erase credentials",
			wantErr:     "username cannot be blank",
			wantEntries: strings.Fields(credentials),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			git.IsolateConfig(t)
			credentialsFile := configureStoreCredentialHelper(t)
			require.NoError(t, os.WriteFile(credentialsFile, []byte(credentials), 0600))

			u := &gitcredentials.Updater{GitClient: &git.Client{}}
			err := u.RejectExisting("github.com", tt.username)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			got, err := os.ReadFile(credentialsFile)
			require.NoError(t, err)
			require.ElementsMatch(t, tt.wantEntries, strings.Fields(string(got)))
		})
	}
}
