package featureflags

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	requestTimeout  = 2 * time.Second
	maxResponseSize = 1 << 20
)

// ErrAuthRejected reports that the remote feature flag API rejected the
// supplied credential with HTTP 401 or 403.
var ErrAuthRejected = errors.New("feature flag API rejected authentication")

// AuthRejectedError carries the HTTP status code for a rejected credential.
type AuthRejectedError struct {
	StatusCode int
}

func (e *AuthRejectedError) Error() string {
	return fmt.Sprintf("feature flags API returned HTTP %d", e.StatusCode)
}

func (e *AuthRejectedError) Unwrap() error {
	return ErrAuthRejected
}

// NewHTTPClient constructs an HTTP client for remote feature flag requests.
// It clones http.DefaultTransport (or builds a fresh http.Transport if the
// global default was wrapped) rather than using `go-gh`'s HTTP client helper so
// it never inherits unrelated `http_unix_socket` config, restricts TLS ALPN and
// protocol negotiation to HTTP/1.1 to avoid HTTP/2 header frame dumps under
// GODEBUG, bypasses proxies for plaintext loopback override URLs, never follows
// redirects (which could leak bearer tokens), and never logs Authorization
// headers.
func NewHTTPClient(appVersion string) *http.Client {
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}

	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	} else {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	transport.Protocols = &protocols
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)

	baseProxy := transport.Proxy
	if baseProxy == nil {
		baseProxy = http.ProxyFromEnvironment
	}
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if req.URL.Scheme == "http" && isLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		return baseProxy(req)
	}

	return &http.Client{
		Transport: &userAgentTransport{
			base:      transport,
			userAgent: formatUserAgent(appVersion),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func formatUserAgent(appVersion string) string {
	if strings.TrimSpace(appVersion) == "" {
		return "GitHub CLI"
	}
	return fmt.Sprintf("GitHub CLI %s", strings.TrimSpace(appVersion))
}

type userAgentTransport struct {
	base      http.RoundTripper
	userAgent string
}

func (t *userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if cloned.Header.Get("User-Agent") == "" {
		cloned.Header.Set("User-Agent", t.userAgent)
	}
	return t.base.RoundTrip(cloned)
}

// FetchFlags calls ViewerAPI/GetFeatureFlags at endpoint using token and returns
// the evaluated boolean values for flagNames.
func FetchFlags(ctx context.Context, client *http.Client, endpoint, token string, flagNames []string) (flags map[string]bool, retErr error) {
	observedAuthRejection := false
	defer func() {
		if retErr != nil && !observedAuthRejection {
			retErr = sanitizeExternalError(retErr, token)
		}
	}()

	if endpoint == "" {
		return nil, errors.New("feature flag endpoint is required")
	}
	if token == "" {
		return nil, errors.New("feature flag auth token is required")
	}
	if len(flagNames) == 0 {
		return map[string]bool{}, nil
	}

	requested := slices.Clone(flagNames)
	slices.Sort(requested)
	requested = slices.Compact(requested)

	reqBody, err := json.Marshal(struct {
		FlagNames []string `json:"flag_names"`
	}{FlagNames: requested})
	if err != nil {
		return nil, fmt.Errorf("encode feature flag request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create feature flag request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	if client == nil {
		client = NewHTTPClient("")
	}
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := noRedirects.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		observedAuthRejection = true
		return nil, &AuthRejectedError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("feature flags API returned HTTP %d", resp.StatusCode)
	}

	body, err := readLimited(resp.Body, maxResponseSize)
	if err != nil {
		return nil, fmt.Errorf("read feature flag response: %w", err)
	}

	return decodeFeatureFlagsResponse(body, requested)
}

func decodeFeatureFlagsResponse(body []byte, requested []string) (map[string]bool, error) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("decode feature flag response: %w", err)
	}
	if top == nil {
		return nil, errors.New("feature flag response must be a JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("feature flag response contains trailing data")
	}

	requestedSet := make(map[string]struct{}, len(requested))
	result := make(map[string]bool, len(requested))
	for _, name := range requested {
		requestedSet[name] = struct{}{}
		result[name] = false
	}

	rawFlags, hasFlags := top["feature_flags"]
	if !hasFlags {
		// Proto3 JSON omits empty repeated fields.
		return result, nil
	}

	trimmed := bytes.TrimSpace(rawFlags)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("feature_flags must be an array")
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, fmt.Errorf("decode feature_flags array: %w", err)
	}

	seen := make(map[string]struct{}, len(entries))
	for _, rawEntry := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &fields); err != nil || fields == nil {
			return nil, errors.New("feature flag entry must be a JSON object")
		}
		rawName, ok := fields["name"]
		if !ok {
			return nil, errors.New("feature flag entry is missing name")
		}
		var name string
		if err := json.Unmarshal(rawName, &name); err != nil || strings.TrimSpace(name) == "" {
			return nil, errors.New("feature flag entry must have a non-blank string name")
		}
		if _, dup := seen[name]; dup {
			return nil, errors.New("duplicate feature flag in response")
		}
		seen[name] = struct{}{}

		enabled := false
		if rawEnabled, hasEnabled := fields["is_enabled"]; hasEnabled {
			if bytes.Equal(bytes.TrimSpace(rawEnabled), []byte("null")) {
				return nil, errors.New("feature flag entry has null is_enabled")
			}
			if err := json.Unmarshal(rawEnabled, &enabled); err != nil {
				return nil, errors.New("feature flag entry has non-boolean is_enabled")
			}
		}

		if _, wanted := requestedSet[name]; wanted {
			result[name] = enabled
		}
	}

	return result, nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("exceeds %d byte limit", limit)
	}
	return data, nil
}

func sanitizeExternalError(err error, token string) error {
	if err == nil {
		return nil
	}
	// Strip any accidental ErrAuthRejected chain from external transport errors
	// so only an observed HTTP 401/403 response triggers 1-hour negative caching.
	if errors.Is(err, ErrAuthRejected) {
		msg := err.Error()
		if token != "" {
			msg = strings.ReplaceAll(msg, token, "[redacted]")
		}
		return errors.New(msg)
	}
	return sanitizeTokenError(err, token)
}

func sanitizeTokenError(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, token) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, token, "[redacted]"))
}
