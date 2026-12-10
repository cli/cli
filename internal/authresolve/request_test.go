package authresolve

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingBodyReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (f *failingBodyReader) Read(p []byte) (int, error) {
	if !f.sent && len(f.prefix) > 0 {
		f.sent = true
		n := copy(p, f.prefix)
		return n, f.err
	}
	return 0, f.err
}

func (f *failingBodyReader) Close() error { return nil }

func newGraphQLRequest(t *testing.T, url string, query string, vars map[string]any) *http.Request {
	t.Helper()
	payload := map[string]any{
		"query":     query,
		"variables": vars,
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	require.NoError(t, err)
	return req
}

func TestRequestOwners(t *testing.T) {
	t.Run("REST paths extract normalized owner on github.com and GHES", func(t *testing.T) {
		tests := []struct {
			url  string
			want []string
		}{
			{url: "https://api.github.com/repos/Acme-Org/app/issues", want: []string{"acme-org"}},
			{url: "https://api.github.com/orgs/MyOrg/members", want: []string{"myorg"}},
			{url: "https://ghe.internal/api/v3/repos/Corp-Team/service/pulls", want: []string{"corp-team"}},
			{url: "https://ghe.internal/api/v3/orgs/Corp-Team/repos", want: []string{"corp-team"}},
			{url: "https://ghe.internal/api/uploads/repos/Corp-Team/service/releases/1/assets", want: []string{"corp-team"}},
			{url: "https://api.github.com/repos/acme", want: nil},
			{url: "https://api.github.com/repos/acme/", want: nil},
			{url: "https://api.github.com/users/octocat", want: nil},
			{url: "https://api.github.com/user", want: nil},
			{url: "https://api.github.com/repos/acme%2Fother/app", want: nil},
		}
		for _, tt := range tests {
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			require.NoError(t, err)
			got, err := RequestOwners(req)
			require.NoError(t, err, tt.url)
			assert.Equal(t, tt.want, got, tt.url)
		}
	})

	t.Run("GraphQL variables and inline arguments extract owners without consuming req.Body", func(t *testing.T) {
		req := newGraphQLRequest(t,
			"https://api.github.com/graphql",
			`query($owner: String!, $repo: String!) { repository(owner: $owner, name: $repo) { id } }`,
			map[string]any{"owner": "AcMe", "repo": "app"},
		)
		got, err := RequestOwners(req)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme"}, got)

		// Original req.Body must remain completely unread for the HTTP transport.
		bodyBytes, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		assert.Contains(t, string(bodyBytes), `"owner":"AcMe"`)

		for _, varKey := range []string{"ownerName", "repositoryOwner", "repoOwner"} {
			r := newGraphQLRequest(t,
				"https://ghe.internal/api/graphql",
				`query { viewer { login } }`,
				map[string]any{varKey: "CorpOrg"},
			)
			got, err := RequestOwners(r)
			require.NoError(t, err, varKey)
			assert.Equal(t, []string{"corporg"}, got, varKey)
		}
	})

	t.Run("GraphQL inline owner, organization, and repositoryOwner work and skip comments and strings", func(t *testing.T) {
		query := `
			# owner: "commented-out"
			# organization(login: "commented-org")
			query($o2: String!) {
				r1: repository(owner: "Acme", name: "a") { id }
				r2: repository(owner: $o2, name: "b") { id }
				org: organization(login: "Beta-Org") { id }
				mut: addComment(input: {
					body: "Check owner: \"not-an-owner\" and organization(login: \"nope\")",
					details: """
						owner: "block-string-fake"
					"""
				}) { clientMutationId }
			}
		`
		req := newGraphQLRequest(t, "https://api.github.com/graphql", query, map[string]any{"o2": "Gamma"})
		got, err := RequestOwners(req)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme", "beta-org", "gamma"}, got)
	})

	t.Run("GraphQL respects operationName and skips variable fallback when inline owner is present", func(t *testing.T) {
		multiOpPayload, err := json.Marshal(map[string]any{
			"operationName": "GetAcme",
			"query": `
				query GetBeta { repository(owner: "beta", name: "app") { ...RepoFields } }
				query GetAcme { repository(owner: "acme", name: $owner) { ...RepoFields } }
				fragment RepoFields on Repository { id }
			`,
			"variables": map[string]any{"owner": "should-not-be-treated-as-owner"},
		})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(multiOpPayload))
		require.NoError(t, err)
		got, err := RequestOwners(req)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme"}, got)
	})

	t.Run("GraphQL handles nil GetBody by restoring req.Body cleanly within and above cap", func(t *testing.T) {
		rawSmall := `{"query":"query($o: String!) { repository(owner: $o, name: \"app\") { id } }","variables":{"o":"acme"}}`
		reqSmall, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", io.NopCloser(strings.NewReader(rawSmall)))
		require.NoError(t, err)
		reqSmall.GetBody = nil

		got, err := RequestOwners(reqSmall)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme"}, got)
		gotSmall, err := io.ReadAll(reqSmall.Body)
		require.NoError(t, err)
		assert.Equal(t, rawSmall, string(gotSmall))
		require.NotNil(t, reqSmall.GetBody)

		big := strings.Repeat("x", maxGraphQLInspectBytes+1024)
		rawBig, err := json.Marshal(map[string]any{
			"query":     `query { viewer { login } }`,
			"variables": map[string]any{"owner": "acme", "blob": big},
		})
		require.NoError(t, err)
		reqBig, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", io.NopCloser(bytes.NewReader(rawBig)))
		require.NoError(t, err)
		reqBig.GetBody = nil

		got, err = RequestOwners(reqBig)
		require.NoError(t, err)
		assert.Nil(t, got)
		gotBig, err := io.ReadAll(reqBig.Body)
		require.NoError(t, err)
		assert.Equal(t, rawBig, gotBig, "oversized body must be restored losslessly")
	})

	t.Run("GraphQL propagates non-EOF read errors from req.Body and req.GetBody", func(t *testing.T) {
		readBoom := errors.New("stream read failed")
		reqBodyErr, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", &failingBodyReader{
			prefix: []byte(`{"query":`),
			err:    readBoom,
		})
		require.NoError(t, err)
		reqBodyErr.GetBody = nil

		got, err := RequestOwners(reqBodyErr)
		require.ErrorIs(t, err, readBoom)
		assert.Nil(t, got)

		// Restored req.Body still replays the prefix and surfaces the exact read error.
		restored, readErr := io.ReadAll(reqBodyErr.Body)
		require.ErrorIs(t, readErr, readBoom)
		assert.Equal(t, `{"query":`, string(restored))

		reqGetBodyErr, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", strings.NewReader("{}"))
		require.NoError(t, err)
		reqGetBodyErr.GetBody = func() (io.ReadCloser, error) {
			return &failingBodyReader{err: readBoom}, nil
		}
		got, err = RequestOwners(reqGetBodyErr)
		require.ErrorIs(t, err, readBoom)
		assert.Nil(t, got)
	})

	t.Run("GraphQL skips oversized GetBody safely", func(t *testing.T) {
		big := strings.Repeat("x", maxGraphQLInspectBytes+1024)
		req := newGraphQLRequest(t, "https://api.github.com/graphql", `query { viewer { login } }`, map[string]any{
			"owner": "acme",
			"blob":  big,
		})
		got, err := RequestOwners(req)
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}
