package shared

import (
	"bytes"
	"testing"

	fd "github.com/cli/cli/v2/internal/featuredetection"
	"github.com/stretchr/testify/assert"
)

func TestPrintListenHint(t *testing.T) {
	tests := []struct {
		name           string
		detector       fd.Detector
		pullRequestURL string
		wantHint       bool
	}{
		{
			name:           "event subscriptions enabled",
			detector:       &fd.EnabledDetectorMock{},
			pullRequestURL: "https://github.com/OWNER/REPO/pull/1",
			wantHint:       true,
		},
		{
			name:           "event subscriptions not enabled",
			detector:       &fd.DisabledDetectorMock{},
			pullRequestURL: "https://github.com/OWNER/REPO/pull/1",
			wantHint:       false,
		},
		{
			name:           "unsupported GHES host",
			detector:       &fd.EnabledDetectorMock{},
			pullRequestURL: "https://ghe.example.com/OWNER/REPO/pull/1",
			wantHint:       false,
		},
		{
			name:           "unsupported GHE.com host",
			detector:       &fd.EnabledDetectorMock{},
			pullRequestURL: "https://example.ghe.com/OWNER/REPO/pull/1",
			wantHint:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			PrintListenHint(&out, tt.detector, tt.pullRequestURL)

			if tt.wantHint {
				assert.Contains(t, out.String(), "gh event listen --resource "+tt.pullRequestURL)
			} else {
				assert.Empty(t, out.String())
			}
		})
	}
}
