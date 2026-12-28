package shared

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/cli/cli/v2/internal/safeurl"
	"github.com/stretchr/testify/require"
)

func Test_typeForFilename(t *testing.T) {
	tests := []struct {
		name string
		file string
		want string
	}{
		{
			name: "tar",
			file: "ball.tar",
			want: "application/x-tar",
		},
		{
			name: "tgz",
			file: "ball.tgz",
			want: "application/x-gtar",
		},
		{
			name: "tar.gz",
			file: "ball.tar.gz",
			want: "application/x-gtar",
		},
		{
			name: "bz2",
			file: "ball.tar.bz2",
			want: "application/x-bzip2",
		},
		{
			name: "zip",
			file: "archive.zip",
			want: "application/zip",
		},
		{
			name: "js",
			file: "app.js",
			want: "application/javascript",
		},
		{
			name: "dmg",
			file: "apple.dmg",
			want: "application/x-apple-diskimage",
		},
		{
			name: "rpm",
			file: "package.rpm",
			want: "application/x-rpm",
		},
		{
			name: "deb",
			file: "package.deb",
			want: "application/x-debian-package",
		},
		{
			name: "no extension",
			file: "myfile",
			want: "application/octet-stream",
		},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			if got := typeForFilename(tt.file); got != tt.want {
				t.Errorf("typeForFilename() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_uploadWithDelete_retry(t *testing.T) {
	retryInterval = 0
	ctx := context.Background()

	tries := 0
	client := &http.Client{Transport: funcTripper(func(req *http.Request) (*http.Response, error) {
		tries++
		if tries == 1 {
			return nil, errors.New("made up exception")
		} else if tries == 2 {
			return &http.Response{
				Request:    req,
				StatusCode: 500,
				Body:       io.NopCloser(bytes.NewBufferString(`{}`)),
			}, nil
		}
		return &http.Response{
			Request:    req,
			StatusCode: 200,
			Body:       io.NopCloser(bytes.NewBufferString(`{}`)),
		}, nil
	})}
	err := uploadWithDelete(ctx, client, "github.com", safeurl.NewImmutableSafeURL("http://example.com/upload"), AssetForUpload{
		Name:  "asset",
		Label: "",
		Size:  8,
		Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBufferString(`somebody`)), nil
		},
		MIMEType: "application/octet-stream",
	})
	if err != nil {
		t.Errorf("uploadWithDelete() error: %v", err)
	}
	if tries != 3 {
		t.Errorf("tries = %d, expected %d", tries, 3)
	}
}

func Test_uploadWithDelete_retryTermination(t *testing.T) {
	oldInterval := retryInterval
	retryInterval = 0
	t.Cleanup(func() { retryInterval = oldInterval })

	for _, tt := range []struct {
		name      string
		status    int
		cancel    bool
		wantTries int
	}{
		{name: "exhausted", status: 500, wantTries: 4},
		{name: "permanent", status: 400, wantTries: 1},
		{name: "canceled", cancel: true, wantTries: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tries := 0
			client := &http.Client{Transport: funcTripper(func(req *http.Request) (*http.Response, error) {
				tries++
				if tt.cancel {
					cancel()
					return nil, errors.New("network failure")
				}
				return &http.Response{Request: req, StatusCode: tt.status, Body: io.NopCloser(bytes.NewBufferString(`{}`))}, nil
			})}
			err := uploadWithDelete(ctx, client, "github.com", safeurl.NewImmutableSafeURL("http://example.com/upload"), AssetForUpload{
				Name: "asset",
				Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewBufferString("data")), nil },
			})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "backoff:")
			require.Equal(t, tt.wantTries, tries)
			if tt.cancel {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

// funcTripper drives uploadWithDelete from a plain function. It is a RoundTripper rather than
// a Do-er because the upload path takes a concrete *http.Client, which is what api.Client needs.
type funcTripper func(*http.Request) (*http.Response, error)

func (f funcTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
