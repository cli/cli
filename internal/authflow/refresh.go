package authflow

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghinstance"
	"github.com/cli/oauth"
	oauthapi "github.com/cli/oauth/api"
)

// timeNow is the clock used to anchor a server-reported token lifetime to an absolute expiry. Callers capture it just
// before initiating the OAuth exchange, so the derived expiry is measured from an instant at or before the moment the
// server issued the token and is therefore never later than the true expiry. It is a package variable so tests can pin
// the anchor and assert the computed expiry deterministically.
var timeNow = time.Now

// refreshExchangeTimeout bounds the token exchange request, including reading the response. gh ignores termination
// signals during the exchange, so this is what ends a hung one. It is a package variable so tests can shorten it.
var refreshExchangeTimeout = 2 * time.Minute

// TokenRefresher exchanges a refresh token for a renewed credential against a host's OAuth token endpoint. It performs
// only the token endpoint request and response parsing; deciding when to refresh and serializing concurrent refreshes
// are the caller's responsibility, per the gh.TokenRefresher contract.
type TokenRefresher struct {
	httpClient   *http.Client
	clientID     string
	clientSecret string
}

// NewTokenRefresher builds a TokenRefresher that renews credentials issued to gh's OAuth app. The provided HTTP client
// should be a plain client that sets no auth or other headers, since the token endpoint is reached without an existing
// token.
func NewTokenRefresher(httpClient *http.Client) *TokenRefresher {
	return &TokenRefresher{
		httpClient:   httpClient,
		clientID:     oauthClientID,
		clientSecret: oauthClientSecret,
	}
}

// Refresh exchanges refreshToken for a renewed credential on hostname. A refresh token the server rejects surfaces as
// an error wrapping gh.ErrRefreshTokenInvalid, so callers can distinguish an unusable refresh token from a transient
// failure without depending on the underlying OAuth library. When the server omits a new refresh token, the returned
// credential keeps refreshToken, since RFC 6749 treats the previous refresh token as still valid in that case.
func (r *TokenRefresher) Refresh(refreshToken, hostname string) (gh.RefreshableCredential, error) {
	host, err := oauth.NewGitHubHost(ghinstance.HostPrefix(hostname))
	if err != nil {
		return gh.RefreshableCredential{}, err
	}

	opts := oauth.RefreshOptions{
		Host:         host,
		ClientID:     r.clientID,
		ClientSecret: r.clientSecret,
		RefreshToken: refreshToken,
		HTTPClient:   r.exchangeClient(),
	}

	// Anchor the token lifetime to the instant just before the exchange. The server reports expires_in relative to
	// when it issues the token, which is at or after this point, so measuring from here never overestimates the
	// expiry. Use UTC so the derived absolute expiry matches the canonical UTC form gh stores and displays.
	requestedAt := timeNow().UTC()
	token, err := oauth.Refresh(opts)
	if err != nil {
		// Translate the library's rejection sentinel to gh's own so callers can classify a rejected refresh token
		// without importing the OAuth library, while preserving the original error in the chain for debugging.
		if errors.Is(err, oauth.ErrRefreshTokenInvalid) {
			return gh.RefreshableCredential{}, fmt.Errorf("%w: %w", gh.ErrRefreshTokenInvalid, err)
		}
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			return gh.RefreshableCredential{}, fmt.Errorf("the token refresh request timed out: %w", err)
		}
		return gh.RefreshableCredential{}, err
	}

	return refreshableCredentialFromAccessToken(token, requestedAt), nil
}

// exchangeClient returns the client for the token exchange: a copy of the configured client, or a default one, whose
// timeout is capped at refreshExchangeTimeout. The configured client is copied so the cap does not leak to its other
// users.
func (r *TokenRefresher) exchangeClient() *http.Client {
	client := &http.Client{}
	if r.httpClient != nil {
		copied := *r.httpClient
		client = &copied
	}
	if client.Timeout == 0 || client.Timeout > refreshExchangeTimeout {
		client.Timeout = refreshExchangeTimeout
	}
	return client
}

// refreshableCredentialFromAccessToken projects an OAuth access token onto gh.RefreshableCredential. It derives each
// absolute expiry by adding the server-reported lifetime (ExpiresIn) to requestedAt, the instant the exchange was
// initiated, rather than trusting any absolute time from the OAuth library. Because requestedAt is at or before the
// server issued the token, the derived expiry is never later than the true expiry. A zero lifetime maps to a nil
// pointer so the refresh gating treats the credential as non-expiring rather than already expired.
func refreshableCredentialFromAccessToken(token *oauthapi.AccessToken, requestedAt time.Time) gh.RefreshableCredential {
	credential := gh.RefreshableCredential{
		AccessToken:           token.Token,
		RefreshToken:          token.RefreshToken,
		ExpiresIn:             int(token.ExpiresIn / time.Second),
		RefreshTokenExpiresIn: int(token.RefreshTokenExpiresIn / time.Second),
	}
	if token.ExpiresIn > 0 {
		credential.ExpiresAt = new(requestedAt.Add(token.ExpiresIn))
	}
	if token.RefreshTokenExpiresIn > 0 {
		credential.RefreshTokenExpiresAt = new(requestedAt.Add(token.RefreshTokenExpiresIn))
	}
	return credential
}

// credentialFromAccessToken projects an OAuth access token onto gh.Credential, reusing
// refreshableCredentialFromAccessToken so the expiry mapping lives in one place. requestedAt is the instant the
// exchange was initiated, used to anchor the token lifetime. The runtime-only Source is left unset; the storage layer
// drops it regardless.
func credentialFromAccessToken(token *oauthapi.AccessToken, requestedAt time.Time) gh.Credential {
	rc := refreshableCredentialFromAccessToken(token, requestedAt)
	return gh.Credential{
		Token:                 rc.AccessToken,
		RefreshToken:          rc.RefreshToken,
		ExpiresIn:             rc.ExpiresIn,
		RefreshTokenExpiresIn: rc.RefreshTokenExpiresIn,
		ExpiresAt:             rc.ExpiresAt,
		RefreshTokenExpiresAt: rc.RefreshTokenExpiresAt,
	}
}

// authResultFromToken projects the OAuth flow's access token and the resolved username onto an AuthResult. A refresh
// token is present only when the server honored the expiring request, so the refreshable credential is gated on it
// rather than on requestRefreshToken. requestedAt anchors any expiring token's lifetime.
func authResultFromToken(token *oauthapi.AccessToken, username string, requestedAt time.Time) *AuthResult {
	result := &AuthResult{
		Token:    token.Token,
		Username: username,
	}
	if token.RefreshToken != "" {
		credential := credentialFromAccessToken(token, requestedAt)
		result.Refreshable = &credential
	}
	return result
}
