package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/pkg/auth"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewHTTPClient(t *testing.T) {
	type args struct {
		config             refreshingConfig
		appVersion         string
		invokingAgent      string
		logVerboseHTTP     bool
		skipDefaultHeaders bool
	}
	tests := []struct {
		name       string
		args       args
		host       string
		wantHeader map[string][]string
		wantStderr string
	}{
		{
			name: "github.com",
			args: args{
				config:         tinyConfig{"github.com:oauth_token": "MYTOKEN"},
				appVersion:     "v1.2.3",
				logVerboseHTTP: false,
			},
			host: "github.com",
			wantHeader: map[string][]string{
				"authorization":        {"token MYTOKEN"},
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "GHES",
			args: args{
				config:     tinyConfig{"example.com:oauth_token": "GHETOKEN"},
				appVersion: "v1.2.3",
			},
			host: "example.com",
			wantHeader: map[string][]string{
				"authorization":        {"token GHETOKEN"},
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "api_host is sent the token of the host it stands in for",
			args: args{
				config: tinyConfig{
					"github.com:oauth_token":    "MYTOKEN",
					"api_host:gateway.internal": "github.com",
				},
				appVersion: "v1.2.3",
			},
			host: "gateway.internal",
			wantHeader: map[string][]string{
				"authorization":        {"token MYTOKEN"},
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "a host with its own token is unaffected by an api_host mapping",
			args: args{
				config: tinyConfig{
					"github.com:oauth_token":       "MYTOKEN",
					"gateway.internal:oauth_token": "OWNTOKEN",
					"api_host:gateway.internal":    "github.com",
				},
				appVersion: "v1.2.3",
			},
			host: "gateway.internal",
			wantHeader: map[string][]string{
				"authorization":        {"token OWNTOKEN"},
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "an unmapped host is still sent no token",
			args: args{
				config: tinyConfig{
					"github.com:oauth_token":    "MYTOKEN",
					"api_host:gateway.internal": "github.com",
				},
				appVersion: "v1.2.3",
			},
			host: "elsewhere.internal",
			wantHeader: map[string][]string{
				"authorization":        nil, // should not be set
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "github.com no authentication token",
			args: args{
				config:         tinyConfig{"example.com:oauth_token": "MYTOKEN"},
				appVersion:     "v1.2.3",
				logVerboseHTTP: false,
			},
			host: "github.com",
			wantHeader: map[string][]string{
				"authorization":        nil, // should not be set
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "GHES no authentication token",
			args: args{
				config:         tinyConfig{"github.com:oauth_token": "MYTOKEN"},
				appVersion:     "v1.2.3",
				logVerboseHTTP: false,
			},
			host: "example.com",
			wantHeader: map[string][]string{
				"authorization":        nil, // should not be set
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: "",
		},
		{
			name: "github.com in verbose mode",
			args: args{
				config:         tinyConfig{"github.com:oauth_token": "MYTOKEN"},
				appVersion:     "v1.2.3",
				logVerboseHTTP: true,
			},
			host: "github.com",
			wantHeader: map[string][]string{
				"authorization":        {"token MYTOKEN"},
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
				"accept":               {"application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"},
			},
			wantStderr: heredoc.Doc(`
				* Request at <time>
				* Request to http://<host>:<port>
				> GET / HTTP/1.1
				> Host: github.com
				> Accept: application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview
				> Authorization: token ████████████████████
				> Content-Type: application/json; charset=utf-8
				> Time-Zone: <timezone>
				> User-Agent: GitHub CLI v1.2.3
				> X-Github-Api-Version: 2022-11-28

				< HTTP/1.1 204 No Content
				< Date: <time>

				* Request took <duration>
			`),
		},
		{
			name: "respect skip default headers option",
			args: args{
				appVersion:         "v1.2.3",
				logVerboseHTTP:     true,
				skipDefaultHeaders: true,
			},
			host: "github.com",
			wantHeader: map[string][]string{
				"accept":               nil,
				"authorization":        nil,
				"content-type":         nil,
				"user-agent":           {"GitHub CLI v1.2.3"},
				"x-github-api-version": {"2022-11-28"},
			},
			wantStderr: heredoc.Doc(`
				* Request at <time>
				* Request to http://<host>:<port>
				> GET / HTTP/1.1
				> Host: github.com
				> Time-Zone: <timezone>
				> User-Agent: GitHub CLI v1.2.3
				> X-Github-Api-Version: 2022-11-28

				< HTTP/1.1 204 No Content
				< Date: <time>

				* Request took <duration>
			`),
		},
		{
			name: "includes invoking agent in user-agent header",
			args: args{
				appVersion:    "v1.2.3",
				invokingAgent: "copilot-cli",
			},
			host: "github.com",
			wantHeader: map[string][]string{
				"user-agent": {"GitHub CLI v1.2.3 Agent/copilot-cli"},
			},
			wantStderr: "",
		},
	}

	var gotReq *http.Request
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReq = r
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, stderr := iostreams.Test()
			client, err := NewHTTPClient(HTTPClientOptions{
				AppVersion:         tt.args.appVersion,
				InvokingAgent:      tt.args.invokingAgent,
				RefreshingConfig:   tt.args.config,
				Log:                ios.ErrOut,
				LogVerboseHTTP:     tt.args.logVerboseHTTP,
				SkipDefaultHeaders: tt.args.skipDefaultHeaders,
			})
			require.NoError(t, err)

			req, err := http.NewRequest("GET", ts.URL, nil)
			req.Header.Set("time-zone", "Europe/Amsterdam")
			req.Host = tt.host
			require.NoError(t, err)

			res, err := client.Do(req)

			require.NoError(t, err)

			for name, value := range tt.wantHeader {
				assert.Equal(t, value, gotReq.Header.Values(name), name)
			}

			assert.Equal(t, 204, res.StatusCode)
			assert.Equal(t, tt.wantStderr, normalizeVerboseLog(stderr.String()))
		})
	}
}

func TestNewHTTPClientRejectsConfigAndRefreshingConfig(t *testing.T) {
	// Config and RefreshingConfig are mutually exclusive, so supplying both is a programming error that must be
	// reported rather than silently picking one.
	_, err := NewHTTPClient(HTTPClientOptions{
		Config:           legacyConfig{},
		RefreshingConfig: tinyConfig{},
	})
	require.EqualError(t, err, "provide either Config or RefreshingConfig, not both")
}

type funcRefreshingConfig struct {
	tokenFn   func(host string) (auth.Credential, auth.RefreshStatus, error)
	apiHostFn func(host string) (string, bool)
}

func (f funcRefreshingConfig) ActiveTokenWithRefresh(host string) (auth.Credential, auth.RefreshStatus, error) {
	return f.tokenFn(host)
}

func (f funcRefreshingConfig) HostForAPIHost(host string) (string, bool) {
	if f.apiHostFn == nil {
		return "", false
	}
	return f.apiHostFn(host)
}

type closeRecordingBody struct {
	io.Reader
	closed bool
}

func (b *closeRecordingBody) Close() error {
	b.closed = true
	return nil
}

func TestCredentialHost(t *testing.T) {
	t.Run("returns request host without checking tokens when no api_host mapping exists", func(t *testing.T) {
		checked := false
		got := CredentialHost("github.com",
			func(string) (string, bool) { return "", false },
			func(string) bool {
				checked = true
				return false
			},
		)
		assert.Equal(t, "github.com", got)
		assert.False(t, checked)
	})

	t.Run("keeps request host when api_host has its own token", func(t *testing.T) {
		got := CredentialHost("gateway.internal",
			func(h string) (string, bool) { return "tenant.ghe.com", h == "gateway.internal" },
			func(h string) bool { return h == "gateway.internal" },
		)
		assert.Equal(t, "gateway.internal", got)
	})

	t.Run("maps to owning host when api_host has no token of its own", func(t *testing.T) {
		got := CredentialHost("gateway.internal",
			func(h string) (string, bool) { return "tenant.ghe.com", h == "gateway.internal" },
			func(string) bool { return false },
		)
		assert.Equal(t, "tenant.ghe.com", got)
	})
}

func TestAddAuthTokenHeaderWithRefreshBehavior(t *testing.T) {
	t.Run("attaches resolved token without mutating caller request or detaching trailers", func(t *testing.T) {
		var gotAuth string
		var gotTrailer http.Header
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get(authorization)
			gotTrailer = req.Trailer
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}

		client := &http.Client{
			Transport: AddAuthTokenHeaderWithRefresh(base, funcRefreshingConfig{
				tokenFn: func(host string) (auth.Credential, auth.RefreshStatus, error) {
					assert.Equal(t, "github.com", host)
					return auth.Credential{Token: "RESOLVED-TOKEN"}, auth.RefreshStatusUnnecessary, nil
				},
			}),
		}

		req, err := http.NewRequest("POST", "https://api.github.com/upload", strings.NewReader("payload"))
		require.NoError(t, err)
		trailers := http.Header{"X-Checksum": nil}
		req.Trailer = trailers

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token RESOLVED-TOKEN", gotAuth)
		assert.Empty(t, req.Header.Get(authorization), "caller request header must not be mutated")
		trailers.Set("X-Checksum", "abc123")
		assert.Equal(t, "abc123", gotTrailer.Get("X-Checksum"), "streaming trailer map must remain shared")
	})

	t.Run("aborts request, closes body, and skips transport on ErrMustAbort", func(t *testing.T) {
		called := false
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}

		client := &http.Client{
			Transport: AddAuthTokenHeaderWithRefresh(base, funcRefreshingConfig{
				tokenFn: func(_ string) (auth.Credential, auth.RefreshStatus, error) {
					return auth.Credential{}, auth.RefreshStatusInapplicable, fmt.Errorf("account not logged in: %w", auth.ErrMustAbort)
				},
			}),
		}

		body := &closeRecordingBody{Reader: strings.NewReader("body")}
		req, err := http.NewRequest("POST", "https://api.github.com/items", body)
		require.NoError(t, err)

		_, err = client.Do(req)
		require.ErrorIs(t, err, auth.ErrMustAbort)
		assert.False(t, called, "request must not reach underlying transport on ErrMustAbort")
		assert.True(t, body.closed, "request body must be closed on ErrMustAbort")
	})

	t.Run("continues best effort on non-abort refresh error with usable token", func(t *testing.T) {
		var gotAuth string
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get(authorization)
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}

		client := &http.Client{
			Transport: AddAuthTokenHeaderWithRefresh(base, funcRefreshingConfig{
				tokenFn: func(_ string) (auth.Credential, auth.RefreshStatus, error) {
					return auth.Credential{Token: "STALE-USABLE-TOKEN"}, auth.RefreshStatusFailed, errors.New("temporary 500")
				},
			}),
		}

		req, err := http.NewRequest("GET", "https://api.github.com/items", nil)
		require.NoError(t, err)

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token STALE-USABLE-TOKEN", gotAuth)
	})

	t.Run("api_host fallback aborts on ErrMustAbort without double-calling gateway token lookup", func(t *testing.T) {
		var lookups []string
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			t.Fatal("transport should not be called on ErrMustAbort")
			return nil, nil
		}}

		client := &http.Client{
			Transport: AddAuthTokenHeaderWithRefresh(base, funcRefreshingConfig{
				apiHostFn: func(h string) (string, bool) {
					return "tenant.ghe.com", h == "gateway.internal"
				},
				tokenFn: func(host string) (auth.Credential, auth.RefreshStatus, error) {
					lookups = append(lookups, host)
					if host == "tenant.ghe.com" {
						return auth.Credential{}, auth.RefreshStatusInapplicable, fmt.Errorf("missing account: %w", auth.ErrMustAbort)
					}
					return auth.Credential{}, auth.RefreshStatusInapplicable, nil
				},
			}),
		}

		req, err := http.NewRequest("GET", "https://gateway.internal/user", nil)
		require.NoError(t, err)

		_, err = client.Do(req)
		require.ErrorIs(t, err, auth.ErrMustAbort)
		assert.Equal(t, []string{"gateway.internal", "tenant.ghe.com"}, lookups)
	})

	t.Run("multi-hop redirect to external host never re-attaches credentials or invokes config", func(t *testing.T) {
		var hop1Auth, hop2Auth, hop3Auth string
		var resolvedHosts []string

		hop1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hop1Auth = r.Header.Get(authorization)
			http.Redirect(w, r, "http://external.example/step1", http.StatusFound)
		}))
		defer hop1Server.Close()

		externalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step1" {
				hop2Auth = r.Header.Get(authorization)
				http.Redirect(w, r, "http://external.example/step2", http.StatusFound)
				return
			}
			hop3Auth = r.Header.Get(authorization)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer externalServer.Close()

		hostToAddr := map[string]string{
			"api.github.com":   hop1Server.Listener.Addr().String(),
			"external.example": externalServer.Listener.Addr().String(),
		}
		dialer := &net.Dialer{}
		baseTransport := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if host, _, err := net.SplitHostPort(addr); err == nil {
					if mapped, ok := hostToAddr[host]; ok {
						addr = mapped
					}
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}

		client := &http.Client{
			Transport: AddAuthTokenHeaderWithRefresh(baseTransport, funcRefreshingConfig{
				tokenFn: func(host string) (auth.Credential, auth.RefreshStatus, error) {
					resolvedHosts = append(resolvedHosts, host)
					if host != "github.com" {
						return auth.Credential{}, auth.RefreshStatusInapplicable, fmt.Errorf("unexpected host %s: %w", host, auth.ErrMustAbort)
					}
					return auth.Credential{Token: "GH-TOKEN"}, auth.RefreshStatusUnnecessary, nil
				},
			}),
		}

		req, err := http.NewRequest("GET", "http://api.github.com/download", nil)
		require.NoError(t, err)

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token GH-TOKEN", hop1Auth)
		assert.Empty(t, hop2Auth)
		assert.Empty(t, hop3Auth)
		assert.Equal(t, []string{"github.com"}, resolvedHosts)
	})

	t.Run("incomplete redirect chain with nil Response.Request skips credential attachment", func(t *testing.T) {
		var gotAuth string
		resolverCalled := false
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get(authorization)
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}

		tr := AddAuthTokenHeaderWithRefresh(base, funcRefreshingConfig{
			tokenFn: func(_ string) (auth.Credential, auth.RefreshStatus, error) {
				resolverCalled = true
				return auth.Credential{Token: "SECRET"}, auth.RefreshStatusUnnecessary, nil
			},
		})

		req, err := http.NewRequest("GET", "https://api.github.com/items", nil)
		require.NoError(t, err)
		req.Response = &http.Response{Request: nil}

		res, err := tr.RoundTrip(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Empty(t, gotAuth)
		assert.False(t, resolverCalled)
	})

	t.Run("prefers requestRefreshingConfig when implemented by refreshingConfig", func(t *testing.T) {
		var gotAuth, gotPath string
		base := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get(authorization)
			return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}

		tr := AddAuthTokenHeaderWithRefresh(base, funcRequestRefreshingConfig{
			reqTokenFn: func(_ context.Context, host string, req *http.Request) (auth.Credential, auth.RefreshStatus, error) {
				assert.Equal(t, "github.com", host)
				gotPath = req.URL.Path
				return auth.Credential{Token: "OWNER-SCOPED-TOKEN"}, auth.RefreshStatusUnnecessary, nil
			},
		})

		client := &http.Client{Transport: tr}
		req, err := http.NewRequest("GET", "https://api.github.com/repos/acme/app", nil)
		require.NoError(t, err)

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "/repos/acme/app", gotPath)
		assert.Equal(t, "token OWNER-SCOPED-TOKEN", gotAuth)
	})

	t.Run("same-host redirect carries forward previous Authorization without re-resolving ownerless path", func(t *testing.T) {
		var hop2Auth string
		resolveCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/acme/app" {
				http.Redirect(w, r, "/repositories/12345", http.StatusMovedPermanently)
				return
			}
			hop2Auth = r.Header.Get(authorization)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		tr := AddAuthTokenHeaderWithRefresh(http.DefaultTransport, funcRequestRefreshingConfig{
			reqTokenFn: func(_ context.Context, _ string, req *http.Request) (auth.Credential, auth.RefreshStatus, error) {
				resolveCalls++
				if strings.HasPrefix(req.URL.Path, "/repos/acme/") {
					return auth.Credential{Token: "BOB-OWNER-TOKEN"}, auth.RefreshStatusUnnecessary, nil
				}
				return auth.Credential{Token: "ALICE-ACTIVE-TOKEN"}, auth.RefreshStatusUnnecessary, nil
			},
		})

		client := &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Simulate stripping Authorization before transport runs so our roundTripper carry-forward is exercised.
				req.Header.Del(authorization)
				return nil
			},
		}
		req, err := http.NewRequest("GET", srv.URL+"/repos/acme/app", nil)
		require.NoError(t, err)

		res, err := client.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
		assert.Equal(t, "token BOB-OWNER-TOKEN", hop2Auth)
		assert.Equal(t, 1, resolveCalls, "same-host redirect should carry forward Authorization instead of re-resolving")
	})
}

type funcRequestRefreshingConfig struct {
	reqTokenFn func(ctx context.Context, host string, req *http.Request) (auth.Credential, auth.RefreshStatus, error)
	apiHostFn  func(host string) (string, bool)
}

func (f funcRequestRefreshingConfig) ActiveTokenWithRefresh(_ string) (auth.Credential, auth.RefreshStatus, error) {
	return auth.Credential{}, auth.RefreshStatusInapplicable, fmt.Errorf("unexpected fallback to ActiveTokenWithRefresh: %w", auth.ErrMustAbort)
}

func (f funcRequestRefreshingConfig) HostForAPIHost(host string) (string, bool) {
	if f.apiHostFn == nil {
		return "", false
	}
	return f.apiHostFn(host)
}

func (f funcRequestRefreshingConfig) ActiveTokenWithRefreshForRequest(ctx context.Context, host string, req *http.Request) (auth.Credential, auth.RefreshStatus, error) {
	return f.reqTokenFn(ctx, host, req)
}

func TestAddAuthTokenHeaderLegacyConfig(t *testing.T) {
	// Regression: the primitive config seam that external callers implement must keep attaching tokens, including the
	// api_host fallback, exactly as it did before refresh support was added.
	var gotAuthorization string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get(authorization)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	host := serverHostname(t, ts.URL)
	cfg := legacyConfig{
		"canonical.example:oauth_token": "CANONICAL-TOKEN",
		"api_host:" + host:              "canonical.example",
	}
	client := &http.Client{Transport: AddAuthTokenHeader(http.DefaultTransport, cfg)}

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)

	res, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, 204, res.StatusCode)
	// The request host has no token of its own, so the token of the canonical host it stands in for is attached.
	assert.Equal(t, "token CANONICAL-TOKEN", gotAuthorization)
}

func TestNewHTTPClientLegacyConfigAttachesToken(t *testing.T) {
	// Regression: HTTPClientOptions.Config (the primitive seam) must keep authenticating requests for external callers.
	var gotAuthorization string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get(authorization)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ios, _, _, _ := iostreams.Test()
	client, err := NewHTTPClient(HTTPClientOptions{
		AppVersion: "v1.2.3",
		Config:     legacyConfig{serverHostname(t, ts.URL) + ":oauth_token": "MYTOKEN"},
		Log:        ios.ErrOut,
	})
	require.NoError(t, err)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)

	res, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, 204, res.StatusCode)
	assert.Equal(t, "token MYTOKEN", gotAuthorization)
}

func TestNewHTTPClientLogHeadlineOnly(t *testing.T) {
	// Under GH_DEBUG=api the client normally logs a full verbose trace. LogHeadlineOnly must keep it non-verbose, so
	// only httpretty's head lines are emitted and the request/response header and body lines are suppressed.
	t.Setenv("GH_DEBUG", "api")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ios, _, _, stderr := iostreams.Test()
	client, err := NewHTTPClient(HTTPClientOptions{
		AppVersion:         "v1.2.3",
		Log:                ios.ErrOut,
		LogHeadlineOnly:    true,
		SkipDefaultHeaders: true,
	})
	require.NoError(t, err)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "github.com"

	res, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, 204, res.StatusCode)

	assert.Equal(t, heredoc.Doc(`
		* Request at <time>
		* Request to http://<host>:<port>
		* Request took <duration>
	`), normalizeVerboseLog(stderr.String()))
}

func TestHTTPClientRedirectAuthenticationHeaderHandling(t *testing.T) {
	// Two servers stand in for two different hosts. A dial map lets the test
	// address them by hostname, so the auth layer compares real hostnames rather
	// than the ephemeral ports of localhost servers, which it no longer treats as
	// part of the host.
	var serverRequest *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverRequest = r
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	var redirectRequest *http.Request
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectRequest = r
		http.Redirect(w, r, "http://canonical.example/", http.StatusFound)
	}))
	defer redirectServer.Close()

	hostToAddr := map[string]string{
		"other.example":     redirectServer.Listener.Addr().String(),
		"canonical.example": server.Listener.Addr().String(),
	}
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, err := net.SplitHostPort(addr); err == nil {
				if mapped, ok := hostToAddr[host]; ok {
					addr = mapped
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	config := tinyConfig{
		"other.example:oauth_token":     "OTHER-TOKEN",
		"canonical.example:oauth_token": "CANONICAL-TOKEN",
	}
	client := &http.Client{Transport: AddAuthTokenHeaderWithRefresh(transport, config)}

	req, err := http.NewRequest("GET", "http://other.example/", nil)
	require.NoError(t, err)

	res, err := client.Do(req)
	require.NoError(t, err)

	// The initial request is authenticated as its own host.
	assert.Equal(t, "token OTHER-TOKEN", redirectRequest.Header.Get(authorization))
	// Following the redirect crosses to a different host, so no token is attached,
	// even though one is configured for that host.
	assert.Equal(t, "", serverRequest.Header.Get(authorization))
	assert.Equal(t, 204, res.StatusCode)
}

// serverHostname returns the hostname of a test server URL, so config can be
// keyed by host, as production config is, rather than host:port.
func serverHostname(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	return u.Hostname()
}

func TestHTTPClientSanitizeJSONControlCharactersC0(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issue := Issue{
			Title: "\u001B[31mRed Title\u001B[0m",
			Body:  "1\u0001 2\u0002 3\u0003 4\u0004 5\u0005 6\u0006 7\u0007 8\u0008 9\t A\r\n B\u000b C\u000c D\r\n E\u000e F\u000f",
			Author: Author{
				ID:    "1",
				Name:  "10\u0010 11\u0011 12\u0012 13\u0013 14\u0014 15\u0015 16\u0016 17\u0017 18\u0018 19\u0019 1A\u001a 1B\u001b 1C\u001c 1D\u001d 1E\u001e 1F\u001f",
				Login: "monalisa \\u00\u001b",
			},
			ActiveLockReason: "Escaped \u001B \\u001B \\\u001B \\\\u001B",
		}
		responseData, _ := json.Marshal(issue)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprint(w, string(responseData))
	}))
	defer ts.Close()

	client, err := NewHTTPClient(HTTPClientOptions{})
	require.NoError(t, err)
	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	var issue Issue
	err = json.Unmarshal(body, &issue)
	require.NoError(t, err)
	assert.Equal(t, "^[[31mRed Title^[[0m", issue.Title)
	assert.Equal(t, "1^A 2^B 3^C 4^D 5^E 6^F 7^G 8\b 9\t A\r\n B\v C\f D\r\n E^N F^O", issue.Body)
	assert.Equal(t, "10^P 11^Q 12^R 13^S 14^T 15^U 16^V 17^W 18^X 19^Y 1A^Z 1B^[ 1C^\\ 1D^] 1E^^ 1F^_", issue.Author.Name)
	assert.Equal(t, "monalisa \\u00^[", issue.Author.Login)
	assert.Equal(t, "Escaped ^[ \\^[ \\^[ \\\\^[", issue.ActiveLockReason)
}

func TestHTTPClientSanitizeControlCharactersC1(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issue := Issue{
			Title: "\xC2\x9B[31mRed Title\xC2\x9B[0m",
			Body:  "80\xC2\x80 81\xC2\x81 82\xC2\x82 83\xC2\x83 84\xC2\x84 85\xC2\x85 86\xC2\x86 87\xC2\x87 88\xC2\x88 89\xC2\x89 8A\xC2\x8A 8B\xC2\x8B 8C\xC2\x8C 8D\xC2\x8D 8E\xC2\x8E 8F\xC2\x8F",
			Author: Author{
				ID:    "1",
				Name:  "90\xC2\x90 91\xC2\x91 92\xC2\x92 93\xC2\x93 94\xC2\x94 95\xC2\x95 96\xC2\x96 97\xC2\x97 98\xC2\x98 99\xC2\x99 9A\xC2\x9A 9B\xC2\x9B 9C\xC2\x9C 9D\xC2\x9D 9E\xC2\x9E 9F\xC2\x9F",
				Login: "monalisa\xC2\xA1",
			},
		}
		responseData, _ := json.Marshal(issue)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprint(w, string(responseData))
	}))
	defer ts.Close()

	client, err := NewHTTPClient(HTTPClientOptions{})
	require.NoError(t, err)
	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	res, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	var issue Issue
	err = json.Unmarshal(body, &issue)
	require.NoError(t, err)
	assert.Equal(t, "^[[31mRed Title^[[0m", issue.Title)
	assert.Equal(t, "80^@ 81^A 82^B 83^C 84^D 85^E 86^F 87^G 88^H 89^I 8A^J 8B^K 8C^L 8D^M 8E^N 8F^O", issue.Body)
	assert.Equal(t, "90^P 91^Q 92^R 93^S 94^T 95^U 96^V 97^W 98^X 99^Y 9A^Z 9B^[ 9C^\\ 9D^] 9E^^ 9F^_", issue.Author.Name)
	assert.Equal(t, "monalisa¡", issue.Author.Login)
}

func TestHTTPClientVerboseLogSanitizesTextBody(t *testing.T) {
	const textBody = "\x1b]0;title\x1b\\\x1b[31mred\x1b[0m"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, textBody)
	}))
	defer ts.Close()

	tests := []struct {
		name      string
		newClient func(log io.Writer) (*http.Client, error)
	}{
		{
			name: "GitHub client",
			newClient: func(log io.Writer) (*http.Client, error) {
				return NewHTTPClient(HTTPClientOptions{Log: log, LogColorize: true, LogVerboseHTTP: true})
			},
		},
		{
			name: "external client under GH_DEBUG=api",
			newClient: func(log io.Writer) (*http.Client, error) {
				t.Setenv("GH_DEBUG", "api")
				return NewExternalHTTPClient(ExternalHTTPClientOptions{Log: log, LogColorize: true})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log strings.Builder
			client, err := tt.newClient(&log)
			require.NoError(t, err)

			res, err := client.Get(ts.URL)
			require.NoError(t, err)
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			require.NoError(t, err)

			assert.Equal(t, textBody, string(body))
			assert.NotContains(t, log.String(), "\x1b")
			assert.Contains(t, log.String(), "^[]0;title^[\\^[[31mred^[[0m")
		})
	}
}

func TestNewHTTPClientVerboseWithoutLog(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	client, err := NewHTTPClient(HTTPClientOptions{LogVerboseHTTP: true})
	require.NoError(t, err)

	res, err := client.Get(ts.URL)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, res.StatusCode)
}

func TestNewHTTPClientTelemetryDisabler(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	tests := []struct {
		name         string
		host         string
		wantDisabled bool
	}{
		{
			name:         "enterprise host triggers disable",
			host:         "ghes.example.com",
			wantDisabled: true,
		},
		{
			name:         "github.com does not trigger disable",
			host:         "github.com",
			wantDisabled: false,
		},
		{
			name:         "tenancy host does not trigger disable",
			host:         "my-company.ghe.com",
			wantDisabled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disabler := &fakeTelemetryDisabler{}
			client, err := NewHTTPClient(HTTPClientOptions{
				TelemetryDisabler: disabler,
			})
			require.NoError(t, err)

			req, err := http.NewRequest("GET", ts.URL, nil)
			require.NoError(t, err)
			req.Host = tt.host

			res, err := client.Do(req)
			require.NoError(t, err)
			assert.Equal(t, 204, res.StatusCode)
			assert.Equal(t, tt.wantDisabled, disabler.disabled, "Disable() called")
		})
	}
}

func TestNewHTTPClientWithoutTelemetryDisabler(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	client, err := NewHTTPClient(HTTPClientOptions{})
	require.NoError(t, err)

	req, err := http.NewRequest("GET", ts.URL, nil)
	require.NoError(t, err)
	req.Host = "ghes.example.com"

	res, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, 204, res.StatusCode)
}

func TestNewExternalHTTPClient(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{
			name: "third-party host",
			url:  "https://example.com/path",
		},
		{
			// Even when talking to GitHub, the external client must not set
			// authorization or any GitHub-specific headers.
			name: "github.com host",
			url:  "https://api.github.com/repos/cli/cli",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotReq *http.Request
			transport := &funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
				gotReq = req
				return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
			}}

			client, err := NewExternalHTTPClient(ExternalHTTPClientOptions{
				AppVersion: "v1.2.3",
				Transport:  transport,
			})
			require.NoError(t, err)

			req, err := http.NewRequest("GET", tt.url, nil)
			require.NoError(t, err)

			res, err := client.Do(req)
			require.NoError(t, err)
			assert.Equal(t, 204, res.StatusCode)

			// No headers should be set by default, except for User-Agent which should include the app version.
			assert.Equal(t, []string{"GitHub CLI v1.2.3"}, gotReq.Header.Values("user-agent"))
			assert.Empty(t, gotReq.Header.Values("authorization"))
			assert.Empty(t, gotReq.Header.Values("x-github-api-version"))
			assert.Empty(t, gotReq.Header.Values("accept"))
			assert.Empty(t, gotReq.Header.Values("content-type"))
			assert.Empty(t, gotReq.Header.Values("time-zone"))
		})
	}
}

type fakeTelemetryDisabler struct {
	disabled bool
}

func (f *fakeTelemetryDisabler) Disable() {
	f.disabled = true
}

type tinyConfig map[string]string

func (c tinyConfig) ActiveTokenWithRefresh(host string) (auth.Credential, auth.RefreshStatus, error) {
	return auth.Credential{Token: c[fmt.Sprintf("%s:%s", host, "oauth_token")]}, auth.RefreshStatusUnnecessary, nil
}

// HostForAPIHost resolves via an "api_host:<apiHost>" key holding the host that
// configured it, mirroring the reverse lookup the real config performs.
func (c tinyConfig) HostForAPIHost(apiHost string) (string, bool) {
	host, ok := c[fmt.Sprintf("%s:%s", "api_host", apiHost)]
	return host, ok
}

// legacyConfig implements the primitive config interface (string return values) that external consumers of this
// package rely on. It exercises the backward-compatible seam that predates refresh support, so the regression tests
// below can prove that seam keeps authenticating requests.
type legacyConfig map[string]string

func (c legacyConfig) ActiveToken(host string) (string, string) {
	return c[fmt.Sprintf("%s:%s", host, "oauth_token")], "oauth_token"
}

func (c legacyConfig) HostForAPIHost(apiHost string) (string, bool) {
	host, ok := c[fmt.Sprintf("%s:%s", "api_host", apiHost)]
	return host, ok
}

var requestAtRE = regexp.MustCompile(`(?m)^\* Request at .+`)
var dateRE = regexp.MustCompile(`(?m)^< Date: .+`)
var hostWithPortRE = regexp.MustCompile(`127\.0\.0\.1:\d+`)
var durationRE = regexp.MustCompile(`(?m)^\* Request took .+`)
var timezoneRE = regexp.MustCompile(`(?m)^> Time-Zone: .+`)

func normalizeVerboseLog(t string) string {
	t = requestAtRE.ReplaceAllString(t, "* Request at <time>")
	t = hostWithPortRE.ReplaceAllString(t, "<host>:<port>")
	t = dateRE.ReplaceAllString(t, "< Date: <time>")
	t = durationRE.ReplaceAllString(t, "* Request took <duration>")
	t = timezoneRE.ReplaceAllString(t, "> Time-Zone: <timezone>")
	return t
}

func TestNewCachedHTTPClientWithStatuses(t *testing.T) {
	tests := []struct {
		name         string
		statuses     []int
		wantStatuses string
	}{
		{
			name:         "with statuses",
			statuses:     []int{http.StatusForbidden, http.StatusNotFound},
			wantStatuses: "403,404",
		},
		{
			name:         "without statuses",
			wantStatuses: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotHeader http.Header
			httpClient := &http.Client{Transport: funcTripper{roundTrip: func(req *http.Request) (*http.Response, error) {
				gotHeader = req.Header
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
			}}}

			client := NewCachedHTTPClientWithStatuses(httpClient, time.Hour, tt.statuses...)
			res, err := client.Get("https://api.github.com/user")
			require.NoError(t, err)
			res.Body.Close()

			assert.Equal(t, "1h0m0s", gotHeader.Get("X-GH-CACHE-TTL"))
			if tt.wantStatuses != "" {
				assert.Equal(t, tt.wantStatuses, gotHeader.Get("X-GH-CACHE-STATUSES"))
			} else {
				// We can't use the Get method because it'll return the same value for both empty and non-existent
				// headers and we want to make sure the header is actually not present.
				assert.Empty(t, gotHeader.Values("X-GH-CACHE-STATUSES"))
			}
		})
	}
}
