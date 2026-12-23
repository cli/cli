package featureflags

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cli/cli/v2/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchFlagsWireContract(t *testing.T) {
	var (
		gotMethod      string
		gotPath        string
		gotAuth        string
		gotContentType string
		gotUserAgent   string
		gotRawBody     []byte
		gotReadErr     error
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		gotUserAgent = r.Header.Get("User-Agent")
		gotRawBody, gotReadErr = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"alpha","is_enabled":true},{"name":"beta"},{"name":"extra_unrequested","is_enabled":true}]}`))
	}))
	defer srv.Close()

	endpoint, err := EndpointURL("github.com", srv.URL)
	require.NoError(t, err)

	client := NewHTTPClient("2.90.0")
	flags, err := FetchFlags(t.Context(), client, endpoint, "ghp_any_stored_token", []string{"zeta", "alpha", "beta", "alpha"})
	require.NoError(t, err)
	require.NoError(t, gotReadErr)

	var gotBody struct {
		FlagNames []string `json:"flag_names"`
	}
	require.NoError(t, json.Unmarshal(gotRawBody, &gotBody))

	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags", gotPath)
	assert.Equal(t, "Bearer ghp_any_stored_token", gotAuth)
	assert.Equal(t, "application/json", gotContentType)
	assert.Equal(t, "GitHub CLI 2.90.0", gotUserAgent)
	assert.Equal(t, []string{"alpha", "beta", "zeta"}, gotBody.FlagNames)
	assert.Equal(t, map[string]bool{
		"alpha": true,
		"beta":  false,
		"zeta":  false,
	}, flags)
}

func TestFetchFlagsResponsesAndErrors(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantFlags   map[string]bool
		wantErr     string
		wantAuthRej bool
	}{
		{
			name:      "empty proto3 JSON object disables all requested flags",
			status:    http.StatusOK,
			body:      `{}`,
			wantFlags: map[string]bool{"flag_a": false, "flag_b": false},
		},
		{
			name:      "empty feature_flags array disables all requested flags",
			status:    http.StatusOK,
			body:      `{"feature_flags":[]}`,
			wantFlags: map[string]bool{"flag_a": false, "flag_b": false},
		},
		{
			name:        "HTTP 401 returns ErrAuthRejected",
			status:      http.StatusUnauthorized,
			body:        `{"code":"unauthenticated"}`,
			wantAuthRej: true,
			wantErr:     "HTTP 401",
		},
		{
			name:        "HTTP 403 returns ErrAuthRejected",
			status:      http.StatusForbidden,
			body:        `{"code":"permission_denied"}`,
			wantAuthRej: true,
			wantErr:     "HTTP 403",
		},
		{
			name:    "HTTP 503 returns transient error",
			status:  http.StatusServiceUnavailable,
			body:    `unavailable`,
			wantErr: "HTTP 503",
		},
		{
			name:    "rejects null top-level JSON",
			status:  http.StatusOK,
			body:    `null`,
			wantErr: "must be a JSON object",
		},
		{
			name:    "rejects null feature_flags",
			status:  http.StatusOK,
			body:    `{"feature_flags":null}`,
			wantErr: "must be an array",
		},
		{
			name:    "rejects trailing data after JSON",
			status:  http.StatusOK,
			body:    `{} trailing`,
			wantErr: "trailing data",
		},
		{
			name:    "rejects blank flag name",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"name":"  ","is_enabled":true}]}`,
			wantErr: "non-blank string name",
		},
		{
			name:    "rejects missing flag name",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"is_enabled":true}]}`,
			wantErr: "non-blank string name",
		},
		{
			name:    "rejects null flag entry",
			status:  http.StatusOK,
			body:    `{"feature_flags":[null]}`,
			wantErr: "must be a JSON object",
		},
		{
			name:    "rejects duplicate flag name without echoing untrusted name",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"name":"untrusted_secret_name","is_enabled":true},{"name":"untrusted_secret_name","is_enabled":false}]}`,
			wantErr: "duplicate feature flag in response",
		},
		{
			name:    "rejects non-boolean is_enabled without echoing untrusted name",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"name":"untrusted_secret_name","is_enabled":"true"}]}`,
			wantErr: "non-boolean is_enabled",
		},
		{
			name:    "rejects null is_enabled without echoing untrusted name",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"name":"untrusted_secret_name","is_enabled":null}]}`,
			wantErr: "null is_enabled",
		},
		{
			name:    "rejects response over 1 MiB",
			status:  http.StatusOK,
			body:    `{"feature_flags":[{"name":"` + strings.Repeat("a", (1<<20)+64) + `","is_enabled":true}]}`,
			wantErr: "exceeds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			endpoint, err := EndpointURL("github.com", srv.URL)
			require.NoError(t, err)

			flags, err := FetchFlags(t.Context(), srv.Client(), endpoint, "gho_test", []string{"flag_a", "flag_b"})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, err.Error(), "untrusted_secret_name")
				if tt.wantAuthRej {
					require.ErrorIs(t, err, ErrAuthRejected)
				} else {
					require.NotErrorIs(t, err, ErrAuthRejected)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantFlags, flags)
		})
	}
}

func TestFetchFlagsDoesNotFollowRedirects(t *testing.T) {
	var redirectHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"flag_a","is_enabled":true}]}`))
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirectSrv.Close()

	endpoint, err := EndpointURL("github.com", redirectSrv.URL)
	require.NoError(t, err)

	_, err = FetchFlags(t.Context(), redirectSrv.Client(), endpoint, "gho_secret_token", []string{"flag_a"})
	require.ErrorContains(t, err, "HTTP 302")
	assert.Zero(t, redirectHits.Load(), "redirect target must never receive redirected request or bearer token")
}

func TestNewHTTPClientIsolationAndHTTP11(t *testing.T) {
	t.Run("ignores http_unix_socket config and forces HTTP/1.1", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, "http_unix_socket: /nonexistent/gh-test.sock\n")
		require.NoError(t, cfg.Write())

		client := NewHTTPClient("2.90.0")
		uaTransport, ok := client.Transport.(*userAgentTransport)
		require.True(t, ok)
		tr, ok := uaTransport.base.(*http.Transport)
		require.True(t, ok)
		assert.False(t, tr.ForceAttemptHTTP2)
		require.NotNil(t, tr.TLSNextProto)
		assert.Empty(t, tr.TLSNextProto)
		require.NotNil(t, tr.TLSClientConfig)
		assert.Equal(t, []string{"http/1.1"}, tr.TLSClientConfig.NextProtos)
		require.NotNil(t, tr.Protocols)
		assert.True(t, tr.Protocols.HTTP1())
		assert.False(t, tr.Protocols.HTTP2())

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"flag_a","is_enabled":true}]}`))
		}))
		defer srv.Close()

		endpoint, err := EndpointURL("github.com", srv.URL)
		require.NoError(t, err)

		flags, err := FetchFlags(t.Context(), client, endpoint, "gho_token", []string{"flag_a"})
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"flag_a": true}, flags)
	})

	t.Run("negotiates HTTP/1.1 over TLS ALPN against an HTTP/2-enabled server", func(t *testing.T) {
		var gotProtoMajor atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotProtoMajor.Store(int32(r.ProtoMajor))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"flag_a","is_enabled":true}]}`))
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()

		client := NewHTTPClient("2.90.0")
		uaTransport, ok := client.Transport.(*userAgentTransport)
		require.True(t, ok)
		tr, ok := uaTransport.base.(*http.Transport)
		require.True(t, ok)
		srvTransport, ok := srv.Client().Transport.(*http.Transport)
		require.True(t, ok)
		tr.TLSClientConfig.RootCAs = srvTransport.TLSClientConfig.RootCAs

		endpoint, err := EndpointURL("github.com", srv.URL)
		require.NoError(t, err)

		flags, err := FetchFlags(t.Context(), client, endpoint, "gho_token", []string{"flag_a"})
		require.NoError(t, err)
		assert.Equal(t, int32(1), gotProtoMajor.Load())
		assert.Equal(t, map[string]bool{"flag_a": true}, flags)
	})

	t.Run("bypasses configured HTTP proxy for mixed-case plaintext loopback override URL", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			proxyHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer proxySrv.Close()

		flagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"flag_a","is_enabled":true}]}`))
		}))
		defer flagSrv.Close()

		proxyURL, err := url.Parse(proxySrv.URL)
		require.NoError(t, err)

		// Install an explicit proxy function on http.DefaultTransport so the test
		// proves loopback bypass deterministically regardless of envProxyOnce order.
		orig := http.DefaultTransport
		cloned := orig.(*http.Transport).Clone()
		cloned.Proxy = http.ProxyURL(proxyURL)
		http.DefaultTransport = cloned
		t.Cleanup(func() { http.DefaultTransport = orig })

		mixedCaseLoopback := strings.Replace(flagSrv.URL, "127.0.0.1", "LOCALHOST", 1)
		endpoint, err := EndpointURL("github.com", mixedCaseLoopback)
		require.NoError(t, err)

		client := NewHTTPClient("2.90.0")
		flags, err := FetchFlags(t.Context(), client, endpoint, "gho_secret_token", []string{"flag_a"})
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"flag_a": true}, flags)
		assert.Zero(t, proxyHits.Load(), "loopback plaintext request must never route through configured proxy")
	})

	t.Run("builds clean transport when http.DefaultTransport is wrapped", func(t *testing.T) {
		orig := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("global wrapper must not be reused")
		})
		t.Cleanup(func() { http.DefaultTransport = orig })

		client := NewHTTPClient("2.90.0")
		uaTransport, ok := client.Transport.(*userAgentTransport)
		require.True(t, ok)
		tr, ok := uaTransport.base.(*http.Transport)
		require.True(t, ok)
		assert.False(t, tr.ForceAttemptHTTP2)
		require.NotNil(t, tr.TLSNextProto)
		assert.Empty(t, tr.TLSNextProto)
		require.NotNil(t, tr.TLSClientConfig)
		assert.Equal(t, []string{"http/1.1"}, tr.TLSClientConfig.NextProtos)
		require.NotNil(t, tr.Protocols)
		assert.True(t, tr.Protocols.HTTP1())
		assert.False(t, tr.Protocols.HTTP2())
	})
}

func TestFetchFlagsSanitizesTokenAndStripsExternalAuthRejected(t *testing.T) {
	t.Run("redacts token from plain transport error", func(t *testing.T) {
		const secret = "gho_very_secret_token"
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial error carrying " + secret)
			}),
		}

		_, err := FetchFlags(t.Context(), client, "https://cafe.github.com/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags", secret, []string{"flag_a"})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
		assert.Contains(t, err.Error(), "[redacted]")
	})

	t.Run("redacts token and strips ErrAuthRejected wrapped by external transport error", func(t *testing.T) {
		const secret = "gho_transport_secret_token"
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("transport wrapped %w carrying %s", ErrAuthRejected, secret)
			}),
		}

		_, err := FetchFlags(t.Context(), client, "https://cafe.github.com/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags", secret, []string{"flag_a"})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrAuthRejected)
		assert.NotContains(t, err.Error(), secret)
		assert.Contains(t, err.Error(), "[redacted]")
	})
}

func TestFetchFlagsHonorsCanceledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	endpoint, err := EndpointURL("github.com", srv.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = FetchFlags(ctx, srv.Client(), endpoint, "gho_token", []string{"flag_a"})
	require.ErrorIs(t, err, context.Canceled)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
