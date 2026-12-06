package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cli/cli/v2/internal/gh/ghtelemetry"
	"github.com/cli/cli/v2/pkg/auth"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/cli/v2/utils"
	ghAPI "github.com/cli/go-gh/v2/pkg/api"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
)

// config is the token source used to authenticate requests. It uses primitive types so packages outside
// github.com/cli/cli/v2 can implement it. It is the public, backward-compatible seam and does not support refreshing an
// expiring token.
type config interface {
	ActiveToken(string) (string, string)
	HostForAPIHost(string) (string, bool)
}

// refreshingConfig is a refresh-aware token source. It can renew a near-expiry token before a request and
// is implemented by gh's own configuration. It references the public auth credential types rather than primitive
// strings so the resolved token and its refresh metadata travel together.
type refreshingConfig interface {
	ActiveTokenWithRefresh(string) (auth.Credential, auth.RefreshStatus, error)
	HostForAPIHost(string) (string, bool)
}

// TokenResolver resolves an authentication credential for a normalized request host.
// Returning an error stops the HTTP request before it is sent.
type TokenResolver interface {
	ResolveToken(ctx context.Context, host string) (auth.Credential, error)
}

// RequestTokenResolver is optionally implemented by a TokenResolver that
// inspects the outgoing HTTP request (for example to apply opt-in owner-based
// multi-account routing).
type RequestTokenResolver interface {
	ResolveRequestToken(ctx context.Context, host string, req *http.Request) (auth.Credential, error)
}

type HTTPClientOptions struct {
	AppVersion    string
	InvokingAgent string
	CacheTTL      time.Duration
	// Config is the primitive, backward-compatible token source for authenticating requests. Provide at most one of
	// Config, RefreshingConfig, or TokenResolver; NewHTTPClient returns an error if multiple are set. A token from
	// Config is used as-is, with no refresh.
	Config config
	// RefreshingConfig is the refresh-aware token source gh supplies for its own clients. Provide at most one of
	// Config, RefreshingConfig, or TokenResolver; NewHTTPClient returns an error if multiple are set. When set, a
	// near-expiry token is refreshed on demand before each request.
	RefreshingConfig refreshingConfig
	// TokenResolver is an error-aware, multi-account token source. Provide at most one of Config, RefreshingConfig,
	// or TokenResolver; NewHTTPClient returns an error if multiple are set.
	TokenResolver  TokenResolver
	EnableCache    bool
	Log            io.Writer
	LogColorize    bool
	LogVerboseHTTP bool
	// LogHeadlineOnly keeps logging non-verbose even when GH_DEBUG requests api tracing, so only httpretty's head
	// lines (timing and URL) are emitted, not request/response headers and bodies. It is used by the token refresher
	// client so a refresh triggered mid request does not dump a full trace into the middle of the user's request log.
	LogHeadlineOnly    bool
	SkipDefaultHeaders bool
	TelemetryDisabler  ghtelemetry.Disabler
}

func NewHTTPClient(opts HTTPClientOptions) (*http.Client, error) {
	if opts.Config != nil && opts.RefreshingConfig != nil && opts.TokenResolver == nil {
		return nil, errors.New("provide either Config or RefreshingConfig, not both")
	}
	if opts.TokenResolver != nil && (opts.Config != nil || opts.RefreshingConfig != nil) {
		return nil, errors.New("provide at most one of Config, RefreshingConfig, or TokenResolver")
	}

	// Provide invalid host, and token values so gh.HTTPClient will not automatically resolve them.
	// The real host and token are inserted at request time.
	clientOpts := ghAPI.ClientOptions{
		Host:               "none",
		AuthToken:          "none",
		LogIgnoreEnv:       true,
		SkipDefaultHeaders: opts.SkipDefaultHeaders,
	}

	debugEnabled, debugValue := utils.IsDebugEnabled()
	if strings.Contains(debugValue, "api") && !opts.LogHeadlineOnly {
		opts.LogVerboseHTTP = true
	}

	if opts.LogVerboseHTTP || debugEnabled {
		setLog(&clientOpts, opts.Log, opts.LogColorize, opts.LogVerboseHTTP)
	}

	ua := fmt.Sprintf("GitHub CLI %s", opts.AppVersion)
	if opts.InvokingAgent != "" {
		ua = fmt.Sprintf("%s Agent/%s", ua, opts.InvokingAgent)
	}

	headers := map[string]string{
		userAgent:  ua,
		apiVersion: apiVersionValue,
	}
	clientOpts.Headers = headers

	if opts.EnableCache {
		clientOpts.EnableCache = opts.EnableCache
		clientOpts.CacheTTL = opts.CacheTTL
	}

	client, err := ghAPI.NewHTTPClient(clientOpts)
	if err != nil {
		return nil, err
	}

	if opts.TokenResolver != nil {
		client.Transport = AddAuthTokenHeaderWithResolver(client.Transport, opts.TokenResolver)
	} else if opts.RefreshingConfig != nil {
		client.Transport = AddAuthTokenHeaderWithRefresh(client.Transport, opts.RefreshingConfig)
	} else if opts.Config != nil {
		client.Transport = AddAuthTokenHeader(client.Transport, opts.Config)
	}

	if opts.TelemetryDisabler != nil {
		client.Transport = telemetryDisablerTransport{
			wrappedTransport:  client.Transport,
			telemetryDisabler: opts.TelemetryDisabler,
		}
	}

	return client, nil
}

// ExternalHTTPClientOptions holds options for creating an external HTTP client.
type ExternalHTTPClientOptions struct {
	AppVersion  string
	Log         io.Writer
	LogColorize bool
	Transport   http.RoundTripper
}

// NewExternalHTTPClient creates an HTTP client for talking to non-GitHub hosts.
// It includes debug logging and a User-Agent header but does not attach any
// authentication tokens or GitHub-specific headers.
func NewExternalHTTPClient(opts ExternalHTTPClientOptions) (*http.Client, error) {
	clientOpts := ghAPI.ClientOptions{
		Host:               "none",
		AuthToken:          "none",
		LogIgnoreEnv:       true,
		SkipDefaultHeaders: true,
		Transport:          opts.Transport,
	}

	debugEnabled, debugValue := utils.IsDebugEnabled()
	logVerboseHTTP := false
	if strings.Contains(debugValue, "api") {
		logVerboseHTTP = true
	}

	if logVerboseHTTP || debugEnabled {
		setLog(&clientOpts, opts.Log, opts.LogColorize, logVerboseHTTP)
	}

	clientOpts.Headers = map[string]string{
		userAgent: fmt.Sprintf("GitHub CLI %s", opts.AppVersion),
	}

	client, err := ghAPI.NewHTTPClient(clientOpts)
	if err != nil {
		return nil, err
	}

	return client, nil
}

// setLog configures the HTTP logger. A verbose log includes response headers and bodies as the server sent them, so
// its output is sanitized. It isn't colorized, since sanitizing would also neutralize the colors.
func setLog(clientOpts *ghAPI.ClientOptions, log io.Writer, colorize, verbose bool) {
	if verbose && log != nil {
		log = sanitizingWriter{w: log}
		colorize = false
	}
	clientOpts.Log = log
	clientOpts.LogColorize = colorize
	clientOpts.LogVerboseHTTP = verbose
}

// sanitizingWriter neutralizes terminal escape sequences and other control characters written through it.
type sanitizingWriter struct {
	w io.Writer
}

func (s sanitizingWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(s.w, iostreams.NewUntrustedBytes(p).String()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func NewCachedHTTPClient(httpClient *http.Client, ttl time.Duration) *http.Client {
	newClient := *httpClient
	newClient.Transport = AddCacheTTLHeader(httpClient.Transport, ttl)
	return &newClient
}

// NewCachedHTTPClientWithStatuses is like NewCachedHTTPClient, but it also caches responses with the given status
// codes, such as 403, which are not cached by default.
func NewCachedHTTPClientWithStatuses(httpClient *http.Client, ttl time.Duration, statuses ...int) *http.Client {
	newClient := NewCachedHTTPClient(httpClient, ttl)
	newClient.Transport = addCacheStatusesHeader(newClient.Transport, statuses...)
	return newClient
}

func addCacheStatusesHeader(rt http.RoundTripper, statuses ...int) http.RoundTripper {
	if len(statuses) == 0 {
		return rt
	}
	values := make([]string, len(statuses))
	for i, status := range statuses {
		values[i] = strconv.Itoa(status)
	}
	value := strings.Join(values, ",")
	return &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
		// If the header is already set in the request, don't overwrite it.
		if req.Header.Get(cacheStatuses) == "" {
			req.Header.Set(cacheStatuses, value)
		}
		return rt.RoundTrip(req)
	}}
}

// AddCacheTTLHeader adds a header to the request telling the cache that the request
// should be cached for a specified amount of time.
func AddCacheTTLHeader(rt http.RoundTripper, ttl time.Duration) http.RoundTripper {
	return &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
		// If the header is already set in the request, don't overwrite it.
		if req.Header.Get(cacheTTL) == "" {
			req.Header.Set(cacheTTL, ttl.String())
		}
		return rt.RoundTrip(req)
	}}
}

// AddAuthTokenHeader adds an authentication token header for the host specified by the request, using the primitive
// token source. It is the backward-compatible entry point retained for external callers of this package; gh's own code
// authenticates through the refresh-aware AddAuthTokenHeaderWithRefresh.
func AddAuthTokenHeader(rt http.RoundTripper, cfg config) http.RoundTripper {
	return addAuthHeaderRoundTripper(rt, func(_ context.Context, host string) (string, error) {
		token, _ := cfg.ActiveToken(host)
		if token == "" {
			// The request may be aimed at a host's api_host, which gh is
			// not logged in to and so has no token of its own. Fall back
			// to the token of the host it stands in for. This only ever
			// adds a token where there would have been none, so hosts we
			// already authenticate keep resolving exactly as before.
			if canonicalHost, ok := cfg.HostForAPIHost(host); ok {
				token, _ = cfg.ActiveToken(canonicalHost)
			}
		}
		return token, nil
	})
}

// AddAuthTokenHeaderWithRefresh is the refresh-aware counterpart of AddAuthTokenHeader. It renews a near-expiry
// token before attaching it, and is the attach helper gh's own code uses so its requests go through the
// refresh path rather than the backward-compatible primitive seam.
func AddAuthTokenHeaderWithRefresh(rt http.RoundTripper, cfg refreshingConfig) http.RoundTripper {
	return addAuthHeaderRoundTripper(rt, func(_ context.Context, host string) (string, error) {
		// Refreshing is best effort because it happens before actual expiry, and expiry checks can be unreliable due
		// to clock skew. Continue with the returned token and let the API determine whether it is valid.
		cred, _, _ := cfg.ActiveTokenWithRefresh(host)
		token := cred.Token
		if token == "" {
			// The request may be aimed at a host's api_host, which gh is
			// not logged in to and so has no token of its own. Fall back
			// to the token of the host it stands in for. This only ever
			// adds a token where there would have been none, so hosts we
			// already authenticate keep resolving exactly as before.
			if canonicalHost, ok := cfg.HostForAPIHost(host); ok {
				cred, _, _ = cfg.ActiveTokenWithRefresh(canonicalHost)
				token = cred.Token
			}
		}
		return token, nil
	})
}

// AddAuthTokenHeaderWithResolver wraps rt using an error-aware TokenResolver.
// If resolver also implements RequestTokenResolver, each request is passed to
// ResolveRequestToken. Resolution errors fail the request before any network
// call is sent.
func AddAuthTokenHeaderWithResolver(rt http.RoundTripper, resolver TokenResolver) http.RoundTripper {
	if reqResolver, ok := resolver.(RequestTokenResolver); ok {
		return addAuthHeaderRoundTripperWithRequest(rt, func(ctx context.Context, host string, req *http.Request) (string, error) {
			cred, err := reqResolver.ResolveRequestToken(ctx, host, req)
			if err != nil {
				return "", err
			}
			return cred.Token, nil
		})
	}
	return addAuthHeaderRoundTripper(rt, func(ctx context.Context, host string) (string, error) {
		cred, err := resolver.ResolveToken(ctx, host)
		if err != nil {
			return "", err
		}
		return cred.Token, nil
	})
}

// addAuthHeaderRoundTripper wraps rt so each request receives the token returned by tokenForHost for its (normalized)
// host, unless the Authorization header is already set or the request is a redirect to a different host. tokenForHost
// encapsulates how the token is resolved across the primitive, refresh-aware, and resolver-backed paths.
func addAuthHeaderRoundTripper(rt http.RoundTripper, tokenForHost func(ctx context.Context, host string) (string, error)) http.RoundTripper {
	return addAuthHeaderRoundTripperWithRequest(rt, func(ctx context.Context, host string, _ *http.Request) (string, error) {
		return tokenForHost(ctx, host)
	})
}

func addAuthHeaderRoundTripperWithRequest(rt http.RoundTripper, tokenForRequest func(ctx context.Context, host string, req *http.Request) (string, error)) http.RoundTripper {
	return &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
		// If the header is already set in the request, don't overwrite it.
		if req.Header.Get(authorization) != "" {
			return rt.RoundTrip(req)
		}

		// Only set header on an initial request or a redirect chain whose hosts all match.
		// If any hop crossed to a different host, do not attach an authentication token header.
		if isCrossHostRedirect(req) {
			return rt.RoundTrip(req)
		}

		// On a same-host redirect, carry forward the previous hop's Authorization
		// header so owner-routed requests redirected to ownerless URLs (such as
		// /repositories/{id}) keep the account selected for the initial request.
		if req.Response != nil && req.Response.Request != nil {
			if prevAuth := req.Response.Request.Header.Get(authorization); prevAuth != "" {
				cloned := *req
				cloned.Header = req.Header.Clone()
				cloned.Header.Set(authorization, prevAuth)
				return rt.RoundTrip(&cloned)
			}
		}

		hostnameInRequest := ghauth.NormalizeHostname(getHostname(req))
		token, err := tokenForRequest(req.Context(), hostnameInRequest, req)
		if err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		if token != "" {
			// Shallow-copy the request and clone only Header so streaming req.Trailer maps stay intact.
			cloned := *req
			cloned.Header = req.Header.Clone()
			cloned.Header.Set(authorization, fmt.Sprintf("token %s", token))
			return rt.RoundTrip(&cloned)
		}

		return rt.RoundTrip(req)
	}}
}

// isCrossHostRedirect reports whether the redirect chain is incomplete or any
// request in the chain had a different hostname from req (case-insensitively).
func isCrossHostRedirect(req *http.Request) bool {
	currentHost := getHostname(req)
	for prev := req.Response; prev != nil; prev = prev.Request.Response {
		if prev.Request == nil {
			return true
		}
		if !strings.EqualFold(currentHost, getHostname(prev.Request)) {
			return true
		}
	}
	return false
}

// ExtractHeader extracts a named header from any response received by this client and,
// if non-blank, saves it to dest.
func ExtractHeader(name string, dest *string) func(http.RoundTripper) http.RoundTripper {
	return func(tr http.RoundTripper) http.RoundTripper {
		return &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			res, err := tr.RoundTrip(req)
			if err == nil {
				if value := res.Header.Get(name); value != "" {
					*dest = value
				}
			}
			return res, err
		}}
	}
}

type funcTripper struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

func (tr funcTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return tr.roundTrip(req)
}

// getHostname returns the hostname the request is addressed to, preferring an
// explicit Host override and falling back to the URL host. Any port in the host
// is stripped, so callers compare on the hostname alone.
func getHostname(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	return (&url.URL{Host: host}).Hostname()
}

type telemetryDisablerTransport struct {
	wrappedTransport  http.RoundTripper
	telemetryDisabler ghtelemetry.Disabler
}

func (t telemetryDisablerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// If the request is aimed at an enterprise host, disable telemetry.
	// Currently, requests that are sent to configured api_hosts will be treated as enterprise hosts,
	// even though they may be GHEC with Data Residency.
	if ghauth.IsEnterprise(getHostname(req)) {
		t.telemetryDisabler.Disable()
	}
	return t.wrappedTransport.RoundTrip(req)
}
