package markdown

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderRepositoryURLs(t *testing.T) {
	const rootReadme = "https://github.com/example.invalid/demo/blob/main/README.md"
	const nestedReadme = "https://github.com/example.invalid/demo/blob/main/docs/README.md"
	const rootPath = "https://github.com/example.invalid/demo/blob/main/"

	tests := []struct {
		name     string
		baseURL  string
		markdown string
		wantURL  string
		wantText string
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
			name:     "regression/root-relative-query-and-fragment",
			baseURL:  rootReadme,
			markdown: "[guide](/docs/guide.md?plain=1#usage)",
			wantURL:  rootPath + "docs/guide.md?plain=1#usage",
		},
		{
			name:     "regression/enterprise-root-relative-link",
			baseURL:  "https://github.example.invalid/example.invalid/demo/blob/release-1/README.md",
			markdown: "[guide](/docs/guide.md)",
			wantURL:  "https://github.example.invalid/example.invalid/demo/blob/release-1/docs/guide.md",
		},
		{
			name:     "control/document-relative-link",
			baseURL:  rootReadme,
			markdown: "[guide](docs/guide.md)",
			wantURL:  rootPath + "docs/guide.md",
		},
		{
			name:     "control/dot-relative-image",
			baseURL:  rootReadme,
			markdown: "![diagram](./assets/diagram.png)",
			wantURL:  rootPath + "assets/diagram.png",
		},
		{
			name:     "control/parent-relative-link",
			baseURL:  nestedReadme,
			markdown: "[contributing](../CONTRIBUTING.md)",
			wantURL:  rootPath + "CONTRIBUTING.md",
		},
		{
			name:     "control/absolute-link",
			baseURL:  rootReadme,
			markdown: "[external](https://example.invalid/guide)",
			wantURL:  "https://example.invalid/guide",
		},
		{
			name:     "control/same-document-anchor",
			baseURL:  rootReadme,
			markdown: "[usage](#usage)",
			wantURL:  rootReadme + "#usage",
		},
		{
			name:     "control/already-supported-html-entity-in-label",
			baseURL:  rootReadme,
			markdown: "[a &amp; b](https://example.invalid/?a=1&b=2)",
			wantURL:  "https://example.invalid/?a=1&b=2",
			wantText: "a & b",
		},
		{
			name:     "control/link-without-base-url",
			markdown: "[guide](/docs/guide.md)",
			wantURL:  "/docs/guide.md",
		},
		{
			name:     "control/image-without-base-url",
			markdown: "![diagram](/assets/diagram.png)",
			wantURL:  "/assets/diagram.png",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GLAMOUR_STYLE", "notty")
			t.Setenv("GH_MDWIDTH", "120")
			got, err := Render(tt.markdown, WithBaseURL(tt.baseURL), WithWrap(0), WithTheme("none"))
			require.NoError(t, err)

			visible := ansi.Strip(got)
			var destinations []string
			for _, match := range regexp.MustCompile("\x1b\\]8;[^;\a]*;([^\a]*)\a").FindAllStringSubmatch(got, -1) {
				if match[1] != "" {
					destinations = append(destinations, match[1])
				}
			}
			t.Logf("base=%q markdown=%q visible=%q hyperlinks=%q", tt.baseURL, tt.markdown, visible, destinations)
			assert.Contains(t, visible, tt.wantURL, "visible URL must retain the repository and branch")
			assert.Contains(t, destinations, tt.wantURL, "clickable URL must retain the repository and branch")
			if tt.wantText != "" {
				assert.Contains(t, visible, tt.wantText)
			}
		})
	}
}

func TestRenderRemoteImagesRemainTextByDefault(t *testing.T) {
	t.Setenv("GLAMOUR_STYLE", "notty")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "image fetching was not authorized", http.StatusForbidden)
	}))
	defer server.Close()

	imageURL := server.URL + "/diagram.png"
	got, err := Render("![diagram]("+imageURL+")", WithTheme("none"), WithWrap(0))
	require.NoError(t, err)
	assert.Zero(t, requests.Load())
	assert.Contains(t, ansi.Strip(got), imageURL)
	assert.NotContains(t, got, "\x1b_G")
	assert.NotContains(t, got, "\x1bP")
}
