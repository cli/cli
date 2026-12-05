package capi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cli/cli/v2/internal/gh"
	"github.com/stretchr/testify/require"
)

// recordingRoundTripper captures the Authorization header of every request it sees and returns a stub 200 response.
type recordingRoundTripper struct {
	authHeaders []string
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.authHeaders = append(r.authHeaders, req.Header.Get("Authorization"))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
}

// sequencedAuthConfig returns a different credential on each call and records the hostname it was asked about, so a
// test can prove the transport resolves a token per request rather than once at construction time.
type sequencedAuthConfig struct {
	creds  []gh.Credential
	status gh.RefreshStatus
	err    error
	calls  []string
}

func (s *sequencedAuthConfig) ActiveTokenWithRefresh(hostname string) (gh.Credential, gh.RefreshStatus, error) {
	cred := s.creds[len(s.calls)]
	s.calls = append(s.calls, hostname)
	return cred, s.status, s.err
}

func TestCAPITransportResolvesFreshTokenPerRequest(t *testing.T) {
	base := &recordingRoundTripper{}
	auth := &sequencedAuthConfig{
		creds:  []gh.Credential{{Token: "token-1"}, {Token: "token-2"}},
		status: gh.RefreshStatusDone,
	}
	ct := newCAPITransport(auth, nil, "github.com", "https://api.githubcopilot.com", base)

	for range 2 {
		req, err := http.NewRequest(http.MethodGet, "https://api.githubcopilot.com/foo", nil)
		require.NoError(t, err)
		_, err = ct.RoundTrip(req)
		require.NoError(t, err)
	}

	// The token is resolved once per request against the configured host, and each freshly resolved token is the one
	// presented on that request. A regression to a single construction-time lookup would reuse one token and fail here.
	require.Equal(t, []string{"github.com", "github.com"}, auth.calls)
	require.Equal(t, []string{"Bearer token-1", "Bearer token-2"}, base.authHeaders)
}

func TestCAPITransportUsesLastTokenWhenRefreshErrors(t *testing.T) {
	base := &recordingRoundTripper{}
	auth := &sequencedAuthConfig{
		creds:  []gh.Credential{{Token: "stale-token"}},
		status: gh.RefreshStatusFailed,
		err:    errors.New("network failure"),
	}
	ct := newCAPITransport(auth, nil, "github.com", "https://api.githubcopilot.com", base)

	req, err := http.NewRequest(http.MethodGet, "https://api.githubcopilot.com/foo", nil)
	require.NoError(t, err)
	resp, err := ct.RoundTrip(req)

	// Refresh is best effort: a failed refresh still yields the last stored token, so the request proceeds with it.
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"Bearer stale-token"}, base.authHeaders)
}

type stubTokenResolver struct {
	cred gh.Credential
	err  error
}

func (s stubTokenResolver) ResolveToken(_ context.Context, _ string) (gh.Credential, error) {
	return s.cred, s.err
}

type closeRecordingBody struct {
	io.Reader
	closed bool
}

func (b *closeRecordingBody) Close() error {
	b.closed = true
	return nil
}

func TestCAPITransportWithResolverPropagatesErrorAndClosesBody(t *testing.T) {
	base := &recordingRoundTripper{}
	ct := newCAPITransport(nil, stubTokenResolver{err: errors.New("account missing")}, "github.com", "https://api.githubcopilot.com", base)

	body := &closeRecordingBody{Reader: strings.NewReader("payload")}
	req, err := http.NewRequest(http.MethodPost, "https://api.githubcopilot.com/foo", body)
	require.NoError(t, err)
	_, err = ct.RoundTrip(req)
	require.EqualError(t, err, "account missing")
	require.Empty(t, base.authHeaders)
	require.True(t, body.closed)
}

func TestCAPITransportCrossHostRedirectSkipsAuth(t *testing.T) {
	base := &recordingRoundTripper{}
	ct := newCAPITransport(nil, stubTokenResolver{cred: gh.Credential{Token: "secret-token"}}, "github.com", "https://api.githubcopilot.com", base)

	initialReq, err := http.NewRequest(http.MethodGet, "https://api.githubcopilot.com/logs", nil)
	require.NoError(t, err)
	hop1Req, err := http.NewRequest(http.MethodGet, "https://storage.external.example/step1", nil)
	require.NoError(t, err)
	hop1Req.Response = &http.Response{Request: initialReq}
	hop2Req, err := http.NewRequest(http.MethodGet, "https://storage.external.example/step2", nil)
	require.NoError(t, err)
	hop2Req.Response = &http.Response{Request: hop1Req}

	_, err = ct.RoundTrip(hop2Req)
	require.NoError(t, err)
	require.Equal(t, []string{""}, base.authHeaders)

	// Incomplete redirect chain with nil Response.Request must also skip auth.
	incompleteReq, err := http.NewRequest(http.MethodGet, "https://api.githubcopilot.com/logs", nil)
	require.NoError(t, err)
	incompleteReq.Response = &http.Response{Request: nil}
	_, err = ct.RoundTrip(incompleteReq)
	require.NoError(t, err)
	require.Equal(t, []string{"", ""}, base.authHeaders)
}

func TestCAPITransportNilGuardsAndEmptyToken(t *testing.T) {
	t.Run("nil transport defaults to http.DefaultTransport", func(t *testing.T) {
		c := NewCAPIClientWithResolver(&http.Client{}, stubTokenResolver{cred: gh.Credential{Token: "tok"}}, "github.com", "https://api.githubcopilot.com")
		ct, ok := c.httpClient.Transport.(*capiTransport)
		require.True(t, ok)
		require.Equal(t, http.DefaultTransport, ct.rp)
	})

	t.Run("nil auth and resolver returns error and closes body", func(t *testing.T) {
		base := &recordingRoundTripper{}
		ct := newCAPITransport(nil, nil, "github.com", "https://api.githubcopilot.com", base)
		body := &closeRecordingBody{Reader: strings.NewReader("payload")}
		req, err := http.NewRequest(http.MethodPost, "https://api.githubcopilot.com/foo", body)
		require.NoError(t, err)
		_, err = ct.RoundTrip(req)
		require.ErrorContains(t, err, "authentication source is not configured")
		require.True(t, body.closed)
		require.Empty(t, base.authHeaders)
	})

	t.Run("empty token fails closed on both resolver and authCfg paths before authenticating base transport", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			newClient func(httpClient *http.Client) *CAPIClient
		}{
			{
				name: "NewCAPIClientWithResolver",
				newClient: func(httpClient *http.Client) *CAPIClient {
					return NewCAPIClientWithResolver(httpClient, stubTokenResolver{cred: gh.Credential{Token: ""}}, "github.com", "https://api.githubcopilot.com")
				},
			},
			{
				name: "NewCAPIClient",
				newClient: func(httpClient *http.Client) *CAPIClient {
					return NewCAPIClient(httpClient, &sequencedAuthConfig{creds: []gh.Credential{{Token: ""}}}, "github.com", "https://api.githubcopilot.com")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Wrap an authenticating base transport that would attach an enterprise token
				// if CAPI delegated an unauthenticated request to it.
				base := &recordingRoundTripper{}
				authBase := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("Authorization") == "" {
						req.Header.Set("Authorization", "token ENTERPRISE_LEAK")
					}
					return base.RoundTrip(req)
				})
				c := tc.newClient(&http.Client{Transport: authBase})
				body := &closeRecordingBody{Reader: strings.NewReader("payload")}
				req, err := http.NewRequest(http.MethodPost, "https://api.githubcopilot.com/foo", body)
				require.NoError(t, err)
				_, err = c.httpClient.Transport.RoundTrip(req)
				require.ErrorContains(t, err, "no authentication token found for github.com")
				require.True(t, body.closed)
				require.Empty(t, base.authHeaders)
			})
		}
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
