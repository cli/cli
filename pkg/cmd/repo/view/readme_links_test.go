package view

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/cli/cli/v2/internal/ghrepo"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestViewRunReadmeURLs(t *testing.T) {
	const rootReadme = "https://github.com/example.invalid/demo/blob/main/README.md"
	const rootPath = "https://github.com/example.invalid/demo/blob/main/"

	for _, tt := range []struct {
		name     string
		baseURL  string
		markdown string
		wantURL  string
	}{
		{
			name:     "regression/root-relative-link",
			baseURL:  rootReadme,
			markdown: "[guide](/docs/guide.md)",
			wantURL:  rootPath + "docs/guide.md",
		},
		{
			name:     "regression/root-relative-image",
			baseURL:  rootReadme,
			markdown: "![diagram](/assets/diagram.png)",
			wantURL:  rootPath + "assets/diagram.png",
		},
		{
			name:     "control/document-relative-link",
			baseURL:  rootReadme,
			markdown: "[guide](docs/guide.md)",
			wantURL:  rootPath + "docs/guide.md",
		},
		{
			name:     "control/absolute-link",
			baseURL:  rootReadme,
			markdown: "[external](https://example.invalid/guide)",
			wantURL:  "https://example.invalid/guide",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, tty := range []bool{true, false} {
				t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
					t.Setenv("GLAMOUR_STYLE", "notty")
					t.Setenv("GH_MDWIDTH", "120")
					t.Setenv("GH_PAGER", "")
					t.Setenv("PAGER", "")
					t.Setenv("CLICOLOR_FORCE", "")
					t.Setenv("NO_COLOR", "1")

					reg := &httpmock.Registry{}
					defer reg.Verify(t)
					reg.Register(
						httpmock.GraphQL(`query RepositoryInfo\b`),
						httpmock.JSONResponse(map[string]any{
							"data": map[string]any{
								"repository": map[string]any{
									"name":        "demo",
									"owner":       map[string]string{"login": "example.invalid"},
									"description": "fixture",
								},
							},
						}),
					)
					reg.Register(
						httpmock.REST("GET", "repos/example.invalid/demo/readme"),
						httpmock.JSONResponse(map[string]string{
							"name":     "README.md",
							"content":  base64.StdEncoding.EncodeToString([]byte(tt.markdown)),
							"html_url": tt.baseURL,
						}),
					)

					ios, _, stdout, stderr := iostreams.Test()
					ios.SetStdinTTY(false)
					ios.SetStdoutTTY(tty)
					ios.SetStderrTTY(false)
					ios.SetColorEnabled(false)
					opts := &ViewOptions{
						IO: ios,
						BaseRepo: func() (ghrepo.Interface, error) {
							return ghrepo.New("example.invalid", "demo"), nil
						},
						HttpClient: func() (*http.Client, error) {
							return &http.Client{Transport: reg}, nil
						},
					}

					require.NoError(t, viewRun(opts))
					assert.Empty(t, stderr.String())
					visible := ansi.Strip(stdout.String())
					t.Logf("tty=%t markdown=%q stdout=%q", tty, tt.markdown, visible)
					if !tty {
						assert.Equal(t, "name:\texample.invalid/demo\ndescription:\tfixture\n--\n"+tt.markdown+"\n", stdout.String())
						return
					}
					assert.Contains(t, visible, tt.wantURL)
					assert.Contains(t, stdout.String(), ";"+tt.wantURL+"\a")
				})
			}
		})
	}
}
