package sync

import (
	"net/http"
	"testing"

	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
)

func TestSyncRemoteRepoWithSpecifiedBranchShowsDestinationBranch(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	reg.Register(
		httpmock.REST("POST", "repos/OWNER/REPO-FORK/merge-upstream"),
		httpmock.StatusStringResponse(200, `{"base_branch": "OWNER:trunk"}`))

	ios, _, stdout, _ := iostreams.Test()
	ios.SetStdinTTY(true)
	ios.SetStdoutTTY(true)

	opts := &SyncOptions{
		IO: ios,
		HttpClient: func() (*http.Client, error) {
			return &http.Client{Transport: reg}, nil
		},
		DestArg: "OWNER/REPO-FORK",
		Branch:  "new-feature",
	}

	err := syncRun(opts)
	assert.NoError(t, err)
	assert.Equal(t, "✓ Synced the \"OWNER:new-feature\" branch from \"OWNER:trunk\"\n", stdout.String())
}
