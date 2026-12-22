package gitcredentials

import (
	"bytes"
	"context"
	"errors"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/git"
)

// An Updater is used to update the git credentials for a given hostname.
type Updater struct {
	GitClient *git.Client
}

// RejectExisting asks the configured git credential helper to remove credentials for the given hostname and username.
// Matching depends on the helper. Credentials saved with different capitalization or under another username may remain.
func (u *Updater) RejectExisting(hostname, username string) error {
	if username == "" {
		return errors.New("username cannot be blank")
	}

	ctx := context.TODO()

	rejectCmd, err := u.GitClient.Command(ctx, "credential", "reject")
	if err != nil {
		return err
	}

	rejectCmd.Stdin = bytes.NewBufferString(heredoc.Docf(`
		protocol=https
		host=%s
		username=%s
	`, hostname, username))

	_, err = rejectCmd.Output()
	return err
}

// Update replaces the git credentials for a given hostname and username without rejecting other accounts.
func (u *Updater) Update(hostname, username, password string) error {
	// clear previous cached credentials
	if err := u.RejectExisting(hostname, username); err != nil {
		return err
	}

	ctx := context.TODO()
	approveCmd, err := u.GitClient.Command(ctx, "credential", "approve")
	if err != nil {
		return err
	}

	approveCmd.Stdin = bytes.NewBufferString(heredoc.Docf(`
		protocol=https
		host=%s
		username=%s
		password=%s
	`, hostname, username, password))

	_, err = approveCmd.Output()
	if err != nil {
		return err
	}

	return nil
}
