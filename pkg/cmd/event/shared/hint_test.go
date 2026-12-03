package shared

import (
	"bytes"
	"testing"

	fd "github.com/cli/cli/v2/internal/featuredetection"
	"github.com/stretchr/testify/assert"
)

func TestPrintListenHint(t *testing.T) {
	tests := []struct {
		name     string
		detector fd.Detector
		wantHint bool
	}{
		{
			name:     "event subscriptions enabled",
			detector: &fd.EnabledDetectorMock{},
			wantHint: true,
		},
		{
			name:     "event subscriptions not enabled",
			detector: &fd.DisabledDetectorMock{},
			wantHint: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			PrintListenHint(&out, tt.detector, "https://github.com/OWNER/REPO/pull/1")

			if tt.wantHint {
				assert.Contains(t, out.String(), "gh event listen --resource https://github.com/OWNER/REPO/pull/1")
			} else {
				assert.Empty(t, out.String())
			}
		})
	}
}
