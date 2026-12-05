package capi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/gh"
)

//go:generate moq -rm -out client_mock.go . CapiClient

// CapiClient defines the methods used by the caller. Implementations
// may be replaced with test doubles in unit tests.
type CapiClient interface {
	ListLatestSessionsForViewer(ctx context.Context, limit int) ([]*Session, error)
	CreateJob(ctx context.Context, owner, repo, problemStatement, baseBranch string, customAgent string) (*Job, error)
	GetJob(ctx context.Context, owner, repo, jobID string) (*Job, error)
	GetSession(ctx context.Context, id string) (*Session, error)
	GetSessionLogs(ctx context.Context, id string) ([]byte, error)
	ListSessionsByResourceID(ctx context.Context, resourceType string, resourceID int64, limit int) ([]*Session, error)
	GetPullRequestDatabaseID(ctx context.Context, hostname string, owner string, repo string, number int) (int64, string, error)
}

// CAPIClient is a client for interacting with the Copilot API
type CAPIClient struct {
	httpClient  *http.Client
	host        string
	capiBaseURL string
}

// authConfig resolves the active token for a GitHub host, refreshing an expiring token when it is near expiry.
// It is satisfied by gh's AuthConfig and lets the transport obtain a fresh token on each request.
type authConfig interface {
	ActiveTokenWithRefresh(hostname string) (gh.Credential, gh.RefreshStatus, error)
}

// NewCAPIClient creates a new CAPI client. Provide an auth source, the user's
// GitHub host, the resolved Copilot API URL, and an HTTP client which will be
// used as the base transport for CAPI requests.
//
// The provided HTTP client will be mutated for use with CAPI, so it should not
// be reused elsewhere.
func NewCAPIClient(httpClient *http.Client, authCfg authConfig, host string, capiBaseURL string) *CAPIClient {
	httpClient.Transport = newCAPITransport(authCfg, nil, host, capiBaseURL, httpClient.Transport)
	return &CAPIClient{
		httpClient:  httpClient,
		host:        host,
		capiBaseURL: capiBaseURL,
	}
}

// NewCAPIClientWithResolver creates a new CAPI client that resolves tokens via
// an error-aware TokenResolver on every request.
func NewCAPIClientWithResolver(httpClient *http.Client, resolver api.TokenResolver, host string, capiBaseURL string) *CAPIClient {
	httpClient.Transport = newCAPITransport(nil, resolver, host, capiBaseURL, httpClient.Transport)
	return &CAPIClient{
		httpClient:  httpClient,
		host:        host,
		capiBaseURL: capiBaseURL,
	}
}

// capiTransport adds the Copilot auth headers
type capiTransport struct {
	rp       http.RoundTripper
	authCfg  authConfig
	resolver api.TokenResolver
	host     string
	capiHost string
}

func newCAPITransport(authCfg authConfig, resolver api.TokenResolver, host string, capiBaseURL string, rp http.RoundTripper) *capiTransport {
	if rp == nil {
		rp = http.DefaultTransport
	}
	capiHost := ""
	if u, err := url.Parse(capiBaseURL); err == nil {
		capiHost = u.Host
	}
	return &capiTransport{
		rp:       rp,
		authCfg:  authCfg,
		resolver: resolver,
		host:     host,
		capiHost: capiHost,
	}
}

func (ct *capiTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Shallow-copy the request and clone only Header so caller headers are not
	// mutated and streaming req.Trailer maps remain intact.
	cloned := *req
	cloned.Header = req.Header.Clone()

	// Do not overwrite an explicit Authorization header and never attach
	// credentials after any cross-host redirect hop.
	if cloned.Header.Get("Authorization") == "" && !isCrossHostRedirect(req) {
		var token string
		switch {
		case ct.resolver != nil:
			cred, err := ct.resolver.ResolveToken(req.Context(), ct.host)
			if err != nil {
				if req.Body != nil {
					_ = req.Body.Close()
				}
				return nil, err
			}
			token = cred.Token
		case ct.authCfg != nil:
			// Refresh is best effort: a failed refresh still yields the last stored token and the API decides its validity.
			cred, _, _ := ct.authCfg.ActiveTokenWithRefresh(ct.host)
			token = cred.Token
		default:
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, errors.New("CAPI authentication source is not configured")
		}
		if token == "" {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, fmt.Errorf("no authentication token found for %s", ct.host)
		}
		cloned.Header.Set("Authorization", "Bearer "+token)
	}

	// Since this RoundTrip is reused for both Copilot API and
	// GitHub API requests, we conditionally add the integration
	// ID only when performing requests to the Copilot API.
	if cloned.URL.Host == ct.capiHost {
		cloned.Header.Add("Copilot-Integration-Id", "copilot-4-cli")

		// Ensure we are not using GitHub API versions while targeting CAPI.
		cloned.Header.Set("X-GitHub-Api-Version", "2026-01-09")
	}
	return ct.rp.RoundTrip(&cloned)
}

func isCrossHostRedirect(req *http.Request) bool {
	currentHost := requestHostname(req)
	for prev := req.Response; prev != nil; prev = prev.Request.Response {
		if prev.Request == nil {
			return true
		}
		if !strings.EqualFold(currentHost, requestHostname(prev.Request)) {
			return true
		}
	}
	return false
}

func requestHostname(r *http.Request) string {
	host := r.Host
	if host == "" && r.URL != nil {
		host = r.URL.Host
	}
	return (&url.URL{Host: host}).Hostname()
}
