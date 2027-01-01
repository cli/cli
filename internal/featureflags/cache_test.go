package featureflags

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/flock"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClock(start time.Time) (*time.Time, func() time.Time) {
	now := start
	return &now, func() time.Time { return now }
}

func envLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestCacheColdRefreshHitAndStaleWhileRevalidate(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice_token
`)
	cacheDir := t.TempDir()
	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

	reg, err := NewRegistry(Definition{
		Name:   "feature_alpha",
		Remote: true,
		EnvVar: "GH_FEATURE_ALPHA",
	})
	require.NoError(t, err)

	var (
		hits     atomic.Int32
		seenAuth atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
	}))
	defer srv.Close()

	// 1. Cold cache miss returns default false and requests refresh.
	res, err := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.False(t, res.Snapshot.Enabled("feature_alpha"))
	assert.True(t, res.NeedsRefresh)

	// 2. Refresh populates override-v1.json without touching production v1.json.
	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	}))
	assert.Equal(t, int32(1), hits.Load())
	assert.Equal(t, "Bearer gho_alice_token", seenAuth.Load())
	_, err = os.Stat(CachePath(cacheDir, srv.URL))
	require.NoError(t, err)
	_, err = os.Stat(CachePath(cacheDir, ""))
	require.ErrorIs(t, err, os.ErrNotExist)

	// 3. Within 1h TTL, LoadFromCache serves cached value with NeedsRefresh=false.
	*now = now.Add(59 * time.Minute)
	res, err = LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.True(t, res.Snapshot.Enabled("feature_alpha"))
	assert.False(t, res.NeedsRefresh)

	// 4. After 1h TTL, stale-while-revalidate still serves cached true while setting NeedsRefresh=true.
	*now = now.Add(2 * time.Minute)
	res, err = LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.True(t, res.Snapshot.Enabled("feature_alpha"))
	assert.True(t, res.NeedsRefresh)

	// 5. Local override satisfies the flag and suppresses unnecessary refresh.
	res, err = LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(map[string]string{"GH_FEATURE_ALPHA": "0"}),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.False(t, res.Snapshot.Enabled("feature_alpha"))
	assert.False(t, res.NeedsRefresh)
}

func TestCacheUpgradeInvalidatesOnNewRequestedFlag(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice_token
`)
	cacheDir := t.TempDir()
	_, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

	regV1, err := NewRegistry(Definition{Name: "flag_old", Remote: true})
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"flag_old","is_enabled":true}]}`))
	}))
	defer srv.Close()

	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          regV1,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	}))

	// Upgrade gh with a newly registered remote flag.
	regV2, err := NewRegistry(
		Definition{Name: "flag_old", Remote: true},
		Definition{Name: "flag_new", Remote: true},
	)
	require.NoError(t, err)

	res, err := LoadFromCache(LoadOptions{
		Registry:          regV2,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.True(t, res.Snapshot.Enabled("flag_old"))
	assert.False(t, res.Snapshot.Enabled("flag_new"))
	assert.True(t, res.NeedsRefresh)
}

func TestCacheSendsAllTokenTypesAndNegativeCachesAuthRejections(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		status int
	}{
		{name: "classic PAT receiving 401", token: "ghp_classic_pat", status: http.StatusUnauthorized},
		{name: "fine-grained PAT receiving 403", token: "github_pat_fine_grained", status: http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := config.NewIsolatedTestConfig(t, "hosts:\n  github.com:\n    user: alice\n    users:\n      alice:\n        oauth_token: "+tt.token+"\n")
			cacheDir := t.TempDir()
			now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

			reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
			require.NoError(t, err)

			var (
				hits     atomic.Int32
				seenAuth atomic.Value
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				seenAuth.Store(r.Header.Get("Authorization"))
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			// Refresh sends the stored token without prefix filtering and caches auth_rejected cleanly.
			require.NoError(t, Refresh(t.Context(), RefreshOptions{
				Registry:          reg,
				Config:            cfg,
				CacheDir:          cacheDir,
				ServerURLOverride: srv.URL,
				HTTPClient:        srv.Client(),
				LookupEnv:         envLookup(nil),
				Now:               nowFn,
			}))
			assert.Equal(t, int32(1), hits.Load())
			assert.Equal(t, "Bearer "+tt.token, seenAuth.Load())

			// Within 1h TTL, LoadFromCache disables the flag and does NOT request refresh.
			*now = now.Add(30 * time.Minute)
			res, err := LoadFromCache(LoadOptions{
				Registry:          reg,
				Config:            cfg,
				CacheDir:          cacheDir,
				ServerURLOverride: srv.URL,
				LookupEnv:         envLookup(nil),
				Now:               nowFn,
			})
			require.NoError(t, err)
			assert.False(t, res.Snapshot.Enabled("feature_alpha"))
			assert.False(t, res.NeedsRefresh)

			// Calling Refresh again inside TTL skips the network call completely.
			require.NoError(t, Refresh(t.Context(), RefreshOptions{
				Registry:          reg,
				Config:            cfg,
				CacheDir:          cacheDir,
				ServerURLOverride: srv.URL,
				HTTPClient:        srv.Client(),
				LookupEnv:         envLookup(nil),
				Now:               nowFn,
			}))
			assert.Equal(t, int32(1), hits.Load())

			// After 1h TTL expires, refresh becomes eligible again.
			*now = now.Add(31 * time.Minute)
			res, err = LoadFromCache(LoadOptions{
				Registry:          reg,
				Config:            cfg,
				CacheDir:          cacheDir,
				ServerURLOverride: srv.URL,
				LookupEnv:         envLookup(nil),
				Now:               nowFn,
			})
			require.NoError(t, err)
			assert.True(t, res.NeedsRefresh)
		})
	}
}

func TestRefreshSkipsExpiredRefreshableCredentialWithoutNegativeCaching(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
`)
	cacheDir := t.TempDir()
	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

	reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
	require.NoError(t, err)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	expiredAt := now.Add(-5 * time.Minute)
	err = Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
		TokenLookup: func(_ context.Context, _, _ string) (gh.Credential, error) {
			return gh.Credential{
				Token:        "gho_expired",
				RefreshToken: "ghr_refresh",
				ExpiresAt:    &expiredAt,
			}, nil
		},
	})
	require.ErrorContains(t, err, "is expired")
	assert.Zero(t, hits.Load())

	// Next startup still sees NeedsRefresh=true (not pinned as 1h auth_rejected).
	res, loadErr := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, loadErr)
	assert.True(t, res.NeedsRefresh)
}

func TestCacheMultiAccountAnyScopeAndLogoutPruning(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
  acme.ghe.com:
    user: bob
    users:
      bob:
        oauth_token: gho_bob
`)
	cacheDir := t.TempDir()
	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

	reg, err := NewRegistry(
		Definition{Name: "active_flag", Scope: ScopeActiveAccount, Remote: true},
		Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true},
	)
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer gho_alice":
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"active_flag","is_enabled":false},{"name":"machine_flag","is_enabled":false}]}`))
		case "Bearer gho_bob":
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"active_flag","is_enabled":true},{"name":"machine_flag","is_enabled":true}]}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	}))

	res, err := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.False(t, res.Snapshot.Enabled("active_flag"))
	assert.True(t, res.Snapshot.Enabled("machine_flag"))
	assert.False(t, res.NeedsRefresh)

	// Simulate logging out bob: immediately stops enabling machine_flag and is pruned on next refresh.
	cfgAfterLogout, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
	res, err = LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfgAfterLogout,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.False(t, res.Snapshot.Enabled("machine_flag"))

	*now = now.Add(2 * time.Hour)
	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfgAfterLogout,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	}))
	cached, _, err := readCache(CachePath(cacheDir, srv.URL))
	require.NoError(t, err)
	assert.Len(t, cached, 1)
	_, hasBob := cached[AccountKey{Host: "acme.ghe.com", User: "bob"}]
	assert.False(t, hasBob)
}

func TestTransientFailurePreservesStaleCacheAndCooldown(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
	cacheDir := t.TempDir()
	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

	reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
	require.NoError(t, err)

	var failServer atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failServer.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
	}))
	defer srv.Close()

	// Seed valid cache first.
	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	}))

	// Advance past TTL and simulate HTTP 503.
	*now = now.Add(2 * time.Hour)
	failServer.Store(true)

	req, err := beginRefresh(cacheDir, srv.URL, nowFn, flock.TryLock, flock.IsUnsupported)
	require.NoError(t, err)
	require.NotNil(t, req)

	refreshErr := Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.ErrorContains(t, refreshErr, "HTTP 503")
	require.NoError(t, recordRefreshFailure(cacheDir, srv.URL, req.AttemptID(), refreshErr, nowFn, flock.TryLock, flock.IsUnsupported))

	// Prior stale value is preserved.
	res, err := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, err)
	assert.True(t, res.Snapshot.Enabled("feature_alpha"))

	// Within 1-minute cooldown, BeginRefresh refuses a new worker and surfaces last error for GH_DEBUG.
	*now = now.Add(30 * time.Second)
	req2, err := beginRefresh(cacheDir, srv.URL, nowFn, flock.TryLock, flock.IsUnsupported)
	require.ErrorContains(t, err, "HTTP 503")
	assert.Nil(t, req2)

	// After 1-minute cooldown expires, BeginRefresh permits a new attempt, and Cancel releases it immediately.
	*now = now.Add(31 * time.Second)
	req3, err := beginRefresh(cacheDir, srv.URL, nowFn, flock.TryLock, flock.IsUnsupported)
	require.NoError(t, err)
	require.NotNil(t, req3)
	require.NoError(t, req3.Cancel())

	req4, err := beginRefresh(cacheDir, srv.URL, nowFn, flock.TryLock, flock.IsUnsupported)
	require.NoError(t, err)
	require.NotNil(t, req4)
}

func TestCacheCISkipReadOnlyGuardAndLockContention(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
	reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
	require.NoError(t, err)

	t.Run("CI skips cache refresh and network requests", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		ciEnv := envLookup(map[string]string{"CI": "true"})
		res, err := LoadFromCache(LoadOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          t.TempDir(),
			ServerURLOverride: srv.URL,
			LookupEnv:         ciEnv,
			Now:               time.Now,
		})
		require.NoError(t, err)
		assert.False(t, res.Snapshot.Enabled("feature_alpha"))
		assert.False(t, res.NeedsRefresh)

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          t.TempDir(),
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         ciEnv,
			Now:               time.Now,
		}))
		assert.Zero(t, hits.Load())
	})

	t.Run("non-writable cache path fails before spawning or calling network", func(t *testing.T) {
		blockingFile := filepath.Join(t.TempDir(), "not-a-directory")
		require.NoError(t, os.WriteFile(blockingFile, []byte("x"), 0o600))

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		req, err := BeginRefresh(blockingFile, srv.URL)
		require.Error(t, err)
		assert.Nil(t, req)

		err = Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          blockingFile,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		})
		require.Error(t, err)
		assert.Zero(t, hits.Load())
	})

	t.Run("read-only cache directory fails BeginRefresh on Unix", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("read-only directory mode test requires non-root Unix")
		}
		roDir := filepath.Join(t.TempDir(), "readonly-cache")
		require.NoError(t, os.MkdirAll(roDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		req, err := BeginRefresh(roDir, "")
		require.Error(t, err)
		assert.Nil(t, req)
	})

	t.Run("active cache lock skips duplicate refresh without calling network", func(t *testing.T) {
		cacheDir := t.TempDir()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		lockPath := CachePath(cacheDir, srv.URL) + ".lock"
		require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
		_, unlock, err := flock.TryLock(lockPath)
		require.NoError(t, err)
		defer unlock()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		}))
		assert.Zero(t, hits.Load())
	})

	t.Run("lock-unsupported filesystem proceeds in degraded mode", func(t *testing.T) {
		cacheDir := t.TempDir()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
		}))
		defer srv.Close()

		unsupportedErr := errors.New("locking unsupported")
		err := refresh(
			t.Context(),
			RefreshOptions{
				Registry:          reg,
				Config:            cfg,
				CacheDir:          cacheDir,
				ServerURLOverride: srv.URL,
				HTTPClient:        srv.Client(),
				LookupEnv:         envLookup(nil),
				Now:               time.Now,
			},
			func(string) (*os.File, func(), error) { return nil, nil, unsupportedErr },
			func(err error) bool { return errors.Is(err, unsupportedErr) },
		)
		require.NoError(t, err)

		res, loadErr := LoadFromCache(LoadOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		})
		require.NoError(t, loadErr)
		assert.True(t, res.Snapshot.Enabled("feature_alpha"))
	})

	t.Run("corrupt or oversized cache falls back to local overrides and triggers healing refresh", func(t *testing.T) {
		cacheDir := t.TempDir()
		cachePath := CachePath(cacheDir, "")
		require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o700))
		require.NoError(t, os.WriteFile(cachePath, []byte("{corrupt json"), 0o600))

		res, err := LoadFromCache(LoadOptions{
			Registry:  reg,
			Config:    cfg,
			CacheDir:  cacheDir,
			LookupEnv: envLookup(nil),
			Now:       time.Now,
		})
		require.ErrorContains(t, err, "decode feature flag cache")
		assert.False(t, res.Snapshot.Enabled("feature_alpha"))
		assert.True(t, res.NeedsRefresh)

		// Oversized cache (> 2 MiB) is also rejected safely.
		oversized := strings.Repeat(" ", maxCacheSize+16)
		require.NoError(t, os.WriteFile(cachePath, []byte(oversized), 0o600))
		res, err = LoadFromCache(LoadOptions{
			Registry:  reg,
			Config:    cfg,
			CacheDir:  cacheDir,
			LookupEnv: envLookup(nil),
			Now:       time.Now,
		})
		require.ErrorContains(t, err, "exceeds")
		assert.True(t, res.NeedsRefresh)
	})

	t.Run("different override endpoint never reuses another endpoint's cached flags", func(t *testing.T) {
		cacheDir := t.TempDir()
		now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
		}))
		defer srvA.Close()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srvA.URL,
			HTTPClient:        srvA.Client(),
			LookupEnv:         envLookup(nil),
			Now:               nowFn,
		}))

		// Querying with a different override server URL ignores srvA's values.
		res, err := LoadFromCache(LoadOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: "http://127.0.0.1:1",
			LookupEnv:         envLookup(nil),
			Now:               nowFn,
		})
		require.NoError(t, err)
		assert.False(t, res.Snapshot.Enabled("feature_alpha"))
		assert.True(t, res.NeedsRefresh)
		_ = now
	})

	t.Run("cache file stores zero credentials or tokens", func(t *testing.T) {
		cacheDir := t.TempDir()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
		}))
		defer srv.Close()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		}))

		raw, err := os.ReadFile(CachePath(cacheDir, srv.URL))
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "gho_alice")

		var doc cacheDocument
		require.NoError(t, json.Unmarshal(raw, &doc))
		assert.Equal(t, 1, doc.Version)
		require.Len(t, doc.Accounts, 1)
		assert.Equal(t, AccountStatusOK, doc.Accounts[0].Status)
	})

	t.Run("bounded token lookup timeout does not block refresh of other accounts", func(t *testing.T) {
		multiCfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
  acme.ghe.com:
    user: bob
    users:
      bob: {}
`)
		anyReg, regErr := NewRegistry(Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true})
		require.NoError(t, regErr)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":true}]}`))
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		refreshErr := Refresh(t.Context(), RefreshOptions{
			Registry:          anyReg,
			Config:            multiCfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
			TokenLookup: func(ctx context.Context, host, user string) (gh.Credential, error) {
				if user == "bob" {
					return gh.Credential{}, context.DeadlineExceeded
				}
				return gh.Credential{Token: "gho_alice"}, nil
			},
		})
		require.ErrorIs(t, refreshErr, context.DeadlineExceeded)

		// alice's refresh still succeeded and populated the cache.
		res, loadErr := LoadFromCache(LoadOptions{
			Registry:          anyReg,
			Config:            multiCfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		})
		require.NoError(t, loadErr)
		assert.True(t, res.Snapshot.Enabled("machine_flag"))
	})
}

func TestBeginRefreshHealsCorruptStateAndAttemptOwnership(t *testing.T) {
	t.Run("heals corrupt, oversized, and future refresh state returning clean nil error", func(t *testing.T) {
		now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))
		futureData, err := json.Marshal(refreshState{
			ScopeHash:   scopeHash(""),
			AttemptID:   "future",
			AttemptedAt: now.Add(10 * time.Minute),
		})
		require.NoError(t, err)

		cases := []struct {
			name    string
			content []byte
		}{
			{name: "corrupt JSON", content: []byte("{bad json")},
			{name: "oversized file", content: []byte(strings.Repeat("x", maxRefreshStateSize+32))},
			{name: "future timestamp", content: futureData},
		}

		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				cacheDir := t.TempDir()
				statePath := CachePath(cacheDir, "") + ".refresh"
				require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
				require.NoError(t, os.WriteFile(statePath, tt.content, 0o600))

				req, beginErr := beginRefresh(cacheDir, "", nowFn, flock.TryLock, flock.IsUnsupported)
				require.NoError(t, beginErr)
				require.NotNil(t, req)
				assert.NotEmpty(t, req.AttemptID())
			})
		}
	})

	t.Run("late failure from attempt A does not overwrite newer attempt B", func(t *testing.T) {
		cacheDir := t.TempDir()
		now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

		reqA, err := beginRefresh(cacheDir, "", nowFn, flock.TryLock, flock.IsUnsupported)
		require.NoError(t, err)
		require.NotNil(t, reqA)

		// Advance past cooldown and start attempt B.
		*now = now.Add(2 * time.Minute)
		reqB, err := beginRefresh(cacheDir, "", nowFn, flock.TryLock, flock.IsUnsupported)
		require.NoError(t, err)
		require.NotNil(t, reqB)
		require.NotEqual(t, reqA.AttemptID(), reqB.AttemptID())

		// Late failure from A must not overwrite B's marker.
		require.NoError(t, recordRefreshFailure(cacheDir, "", reqA.AttemptID(), errors.New("stale failure A"), nowFn, flock.TryLock, flock.IsUnsupported))

		state, readErr := readRefreshState(CachePath(cacheDir, "")+".refresh", *now)
		require.NoError(t, readErr)
		assert.Equal(t, reqB.AttemptID(), state.AttemptID)
		assert.Empty(t, state.LastError)

		// Attempt B's own failure IS recorded.
		require.NoError(t, recordRefreshFailure(cacheDir, "", reqB.AttemptID(), errors.New("failure B"), nowFn, flock.TryLock, flock.IsUnsupported))
		state, readErr = readRefreshState(CachePath(cacheDir, "")+".refresh", *now)
		require.NoError(t, readErr)
		assert.Equal(t, reqB.AttemptID(), state.AttemptID)
		assert.Equal(t, "failure B", state.LastError)
	})

	t.Run("encoded refresh state stays within 4 KiB even with heavy JSON escaping", func(t *testing.T) {
		cacheDir := t.TempDir()
		_, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

		req, err := beginRefresh(cacheDir, "", nowFn, flock.TryLock, flock.IsUnsupported)
		require.NoError(t, err)
		require.NotNil(t, req)

		// Every '<' escapes to "\u003c" (6 bytes in JSON).
		heavyErr := errors.New(strings.Repeat("<", 1024))
		require.NoError(t, recordRefreshFailure(cacheDir, "", req.AttemptID(), heavyErr, nowFn, flock.TryLock, flock.IsUnsupported))

		statePath := CachePath(cacheDir, "") + ".refresh"
		raw, err := os.ReadFile(statePath)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(raw), maxRefreshStateSize)

		_, err = readRefreshState(statePath, nowFn())
		require.NoError(t, err)
	})

	t.Run("rejects empty attempt ID without touching refresh state", func(t *testing.T) {
		cacheDir := t.TempDir()
		_, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

		req, err := beginRefresh(cacheDir, "", nowFn, flock.TryLock, flock.IsUnsupported)
		require.NoError(t, err)
		require.NotNil(t, req)

		err = recordRefreshFailure(cacheDir, "", "", errors.New("unowned error"), nowFn, flock.TryLock, flock.IsUnsupported)
		require.ErrorContains(t, err, "attempt ID is required")

		state, readErr := readRefreshState(CachePath(cacheDir, "")+".refresh", nowFn())
		require.NoError(t, readErr)
		assert.Equal(t, req.AttemptID(), state.AttemptID)
		assert.Empty(t, state.LastError)
	})

	t.Run("skips RecordRefreshFailure and Cancel when lock is unsupported", func(t *testing.T) {
		cacheDir := t.TempDir()
		_, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))

		unsupportedErr := errors.New("lock unsupported")
		req, err := beginRefresh(
			cacheDir,
			"",
			nowFn,
			func(string) (*os.File, func(), error) { return nil, nil, unsupportedErr },
			func(e error) bool { return errors.Is(e, unsupportedErr) },
		)
		require.NoError(t, err)
		require.NotNil(t, req)

		require.NoError(t, recordRefreshFailure(
			cacheDir,
			"",
			req.AttemptID(),
			errors.New("unlocked failure"),
			nowFn,
			func(string) (*os.File, func(), error) { return nil, nil, unsupportedErr },
			func(e error) bool { return errors.Is(e, unsupportedErr) },
		))

		statePath := CachePath(cacheDir, "") + ".refresh"
		state, readErr := readRefreshState(statePath, nowFn())
		require.NoError(t, readErr)
		assert.Empty(t, state.LastError)

		require.NoError(t, req.Cancel())
		_, statErr := os.Stat(statePath)
		require.NoError(t, statErr, "Cancel without lock ownership must leave refresh state intact")
	})
}

func TestRefreshLegacySingleUserAndNonNormalizedHosts(t *testing.T) {
	t.Run("authenticates legacy host-level oauth_token without reading GH_TOKEN", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: legacy-alice
    oauth_token: gho_legacy_config_token
`)
		reg, err := NewRegistry(Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true})
		require.NoError(t, err)

		var seenAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":true}]}`))
		}))
		defer srv.Close()

		// Even with GH_TOKEN exported, Refresh must use the stored config token, not GH_TOKEN.
		cacheDir := t.TempDir()
		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(map[string]string{"GH_TOKEN": "ghp_env_must_not_be_used"}),
			Now:               time.Now,
		}))
		assert.Equal(t, "Bearer gho_legacy_config_token", seenAuth.Load())
	})

	t.Run("authenticates legacy unkeyed keyring token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: legacy-keyring-user
`)
		require.NoError(t, keyring.Set("gh:github.com", "", "gho_legacy_keyring_token"))

		reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
		require.NoError(t, err)

		var seenAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
		}))
		defer srv.Close()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          t.TempDir(),
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		}))
		assert.Equal(t, "Bearer gho_legacy_keyring_token", seenAuth.Load())
	})

	t.Run("authenticates non-normalized raw host key in hosts.yml", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  api.acme.ghe.com:
    user: bob
    users:
      bob:
        oauth_token: gho_raw_host_bob
`)
		reg, err := NewRegistry(Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true})
		require.NoError(t, err)

		var seenAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":true}]}`))
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		}))
		assert.Equal(t, "Bearer gho_raw_host_bob", seenAuth.Load())

		res, loadErr := LoadFromCache(LoadOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		})
		require.NoError(t, loadErr)
		assert.True(t, res.Snapshot.Enabled("machine_flag"))
		assert.False(t, res.NeedsRefresh)
	})

	t.Run("does not fall back to top-level global oauth_token when host has no token", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `oauth_token: gho_global_must_not_leak
hosts:
  github.com:
    user: alice
`)
		reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
		require.NoError(t, err)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_alpha","is_enabled":true}]}`))
		}))
		defer srv.Close()

		err = Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          t.TempDir(),
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               time.Now,
		})
		require.Error(t, err)
		assert.Zero(t, hits.Load(), "global top-level oauth_token must never be used for a host with no stored token")
	})
}

func TestRefreshStopsRemainingLookupsOnCancellationAndPersistsCompletedAccounts(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  acme.ghe.com:
    user: bob
    users:
      bob: {}
  github.com:
    user: alice
    users:
      alice: {}
`)
	reg, err := NewRegistry(Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":true}]}`))
	}))
	defer srv.Close()

	var served atomic.Int32
	baseClient := srv.Client()
	cancelingClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := baseClient.Transport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if served.Add(1) == 1 {
				resp.Body = &onCloseReadCloser{ReadCloser: resp.Body, onClose: cancel}
			}
			return resp, nil
		}),
	}

	var lookedUp []string
	cacheDir := t.TempDir()
	refreshErr := Refresh(ctx, RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        cancelingClient,
		LookupEnv:         envLookup(nil),
		Now:               time.Now,
		TokenLookup: func(_ context.Context, _, user string) (gh.Credential, error) {
			lookedUp = append(lookedUp, user)
			return gh.Credential{Token: "gho_" + user}, nil
		},
	})
	require.ErrorIs(t, refreshErr, context.Canceled)
	assert.Equal(t, []string{"bob"}, lookedUp, "second account lookup must be skipped after cancellation")

	// The account fetched before cancellation is still persisted to cache.
	res, loadErr := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               time.Now,
	})
	require.NoError(t, loadErr)
	assert.True(t, res.Snapshot.Enabled("machine_flag"))
}

type onCloseReadCloser struct {
	io.ReadCloser
	onClose func()
}

func (c *onCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.onClose != nil {
		c.onClose()
	}
	return err
}

func TestRawConfigHostOverrideNotBypassedByNormalizedCache(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  api.acme.ghe.com:
    user: bob
    feature_x: disabled
    users:
      bob:
        oauth_token: gho_bob
`)
	t.Setenv("GH_HOST", "api.acme.ghe.com")

	reg, err := NewRegistry(Definition{
		Name:      "feature_x",
		Scope:     ScopeActiveAccount,
		Remote:    true,
		ConfigKey: "feature_x",
	})
	require.NoError(t, err)

	now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()
	ep, err := EndpointURL("acme.ghe.com", "")
	require.NoError(t, err)
	require.NoError(t, writeCache(CachePath(cacheDir, ""), map[AccountKey]cachedAccountEntry{
		{Host: "acme.ghe.com", User: "bob"}: {
			Host:           "acme.ghe.com",
			User:           "bob",
			Endpoint:       ep,
			FetchedAt:      now.Add(-5 * time.Minute),
			RequestedFlags: []string{"feature_x"},
			Status:         AccountStatusOK,
			Flags:          map[string]bool{"feature_x": true},
		},
	}, nil))

	res, loadErr := LoadFromCache(LoadOptions{
		Registry:  reg,
		Config:    cfg,
		CacheDir:  cacheDir,
		LookupEnv: envLookup(nil),
		Now:       func() time.Time { return now },
	})
	require.NoError(t, loadErr)
	assert.False(t, res.Snapshot.Enabled("feature_x"), "host-level disabled override under api.acme.ghe.com must win over cached acme.ghe.com true")
	assert.False(t, res.NeedsRefresh)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_x","is_enabled":true}]}`))
	}))
	defer srv.Close()

	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               func() time.Time { return now },
	}))
	assert.Zero(t, hits.Load(), "Refresh must respect raw host config override and skip remote fetch")
}

func TestCanonicalHostConfigOverrideWinsOverGlobal(t *testing.T) {
	t.Run("canonical host disabled overrides global enabled and skips remote refresh", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `feature_x: enabled
hosts:
  api.acme.ghe.com:
    user: bob
    users:
      bob:
        oauth_token: gho_bob
  acme.ghe.com:
    feature_x: disabled
`)
		t.Setenv("GH_HOST", "api.acme.ghe.com")

		reg, err := NewRegistry(Definition{
			Name:      "feature_x",
			Scope:     ScopeActiveAccount,
			Remote:    true,
			ConfigKey: "feature_x",
		})
		require.NoError(t, err)

		now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
		cacheDir := t.TempDir()
		ep, err := EndpointURL("acme.ghe.com", "")
		require.NoError(t, err)
		require.NoError(t, writeCache(CachePath(cacheDir, ""), map[AccountKey]cachedAccountEntry{
			{Host: "acme.ghe.com", User: "bob"}: {
				Host:           "acme.ghe.com",
				User:           "bob",
				Endpoint:       ep,
				FetchedAt:      now.Add(-5 * time.Minute),
				RequestedFlags: []string{"feature_x"},
				Status:         AccountStatusOK,
				Flags:          map[string]bool{"feature_x": true},
			},
		}, nil))

		res, loadErr := LoadFromCache(LoadOptions{
			Registry:  reg,
			Config:    cfg,
			CacheDir:  cacheDir,
			LookupEnv: envLookup(nil),
			Now:       func() time.Time { return now },
		})
		require.NoError(t, loadErr)
		assert.False(t, res.Snapshot.Enabled("feature_x"), "canonical host disabled override must beat global enabled")
		assert.False(t, res.NeedsRefresh)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_x","is_enabled":true}]}`))
		}))
		defer srv.Close()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               func() time.Time { return now },
		}))
		assert.Zero(t, hits.Load(), "Refresh must respect canonical host config override and skip remote fetch")
	})

	t.Run("uppercase GH_HOST with GH_TOKEN honors canonical hosts.github.com disabled over global enabled", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `feature_x: enabled
hosts:
  github.com:
    user: alice
    feature_x: disabled
`)
		t.Setenv("GH_HOST", "GITHUB.COM")
		t.Setenv("GH_TOKEN", "ghp_envtoken")

		reg, err := NewRegistry(Definition{
			Name:      "feature_x",
			Scope:     ScopeActiveAccount,
			Remote:    true,
			ConfigKey: "feature_x",
		})
		require.NoError(t, err)

		res, loadErr := LoadFromCache(LoadOptions{
			Registry:  reg,
			Config:    cfg,
			CacheDir:  t.TempDir(),
			LookupEnv: envLookup(map[string]string{"GH_TOKEN": "ghp_envtoken"}),
			Now:       time.Now,
		})
		require.NoError(t, loadErr)
		assert.False(t, res.Snapshot.Enabled("feature_x"), "hosts.github.com disabled must beat global enabled when GH_HOST=GITHUB.COM with GH_TOKEN")
		assert.False(t, res.NeedsRefresh)
	})

	t.Run("exact host override without user entry beats canonical host and global enabled", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `feature_x: enabled
hosts:
  acme.ghe.com:
    user: bob
    feature_x: enabled
    users:
      bob:
        oauth_token: gho_bob
  api.acme.ghe.com:
    feature_x: disabled
`)
		t.Setenv("GH_HOST", "api.acme.ghe.com")

		reg, err := NewRegistry(Definition{
			Name:      "feature_x",
			Scope:     ScopeActiveAccount,
			Remote:    true,
			ConfigKey: "feature_x",
		})
		require.NoError(t, err)

		now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
		cacheDir := t.TempDir()
		ep, err := EndpointURL("acme.ghe.com", "")
		require.NoError(t, err)
		require.NoError(t, writeCache(CachePath(cacheDir, ""), map[AccountKey]cachedAccountEntry{
			{Host: "acme.ghe.com", User: "bob"}: {
				Host:           "acme.ghe.com",
				User:           "bob",
				Endpoint:       ep,
				FetchedAt:      now.Add(-5 * time.Minute),
				RequestedFlags: []string{"feature_x"},
				Status:         AccountStatusOK,
				Flags:          map[string]bool{"feature_x": true},
			},
		}, nil))

		res, loadErr := LoadFromCache(LoadOptions{
			Registry:  reg,
			Config:    cfg,
			CacheDir:  cacheDir,
			LookupEnv: envLookup(nil),
			Now:       func() time.Time { return now },
		})
		require.NoError(t, loadErr)
		assert.False(t, res.Snapshot.Enabled("feature_x"), "exact host api.acme.ghe.com disabled must beat canonical acme.ghe.com enabled and global enabled")
		assert.False(t, res.NeedsRefresh)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"feature_x","is_enabled":true}]}`))
		}))
		defer srv.Close()

		require.NoError(t, Refresh(t.Context(), RefreshOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			HTTPClient:        srv.Client(),
			LookupEnv:         envLookup(nil),
			Now:               func() time.Time { return now },
		}))
		assert.Zero(t, hits.Load(), "Refresh must respect exact host config override even when active user is configured under canonical host")
	})
}

func TestRefreshFairSchedulingPreventsStarvationAcrossAttempts(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: a-slow
    users:
      a-slow: {}
      b-slow: {}
      c-healthy: {}
`)
	reg, err := NewRegistry(Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true})
	require.NoError(t, err)

	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))
	cacheDir := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer gho_c-healthy" {
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":true}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"machine_flag","is_enabled":false}]}`))
	}))
	defer srv.Close()

	// Run 1: a-slow and b-slow time out and exhaust the overall budget before c-healthy is reached.
	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	var run1Order []string
	err1 := Refresh(ctx1, RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
		TokenLookup: func(_ context.Context, _, user string) (gh.Credential, error) {
			run1Order = append(run1Order, user)
			*now = now.Add(2 * time.Second)
			if user == "b-slow" {
				cancel1()
			}
			return gh.Credential{}, context.DeadlineExceeded
		},
	})
	require.Error(t, err1)
	assert.Equal(t, []string{"a-slow", "b-slow"}, run1Order)

	// Run 2 (later): c-healthy has never been attempted so fair ordering runs it FIRST
	// before the slow accounts can exhaust the budget again.
	*now = now.Add(2 * time.Minute)
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	var run2Order []string
	err2 := Refresh(ctx2, RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
		TokenLookup: func(_ context.Context, _, user string) (gh.Credential, error) {
			run2Order = append(run2Order, user)
			if user == "c-healthy" {
				return gh.Credential{Token: "gho_c-healthy"}, nil
			}
			*now = now.Add(2 * time.Second)
			cancel2()
			return gh.Credential{}, context.DeadlineExceeded
		},
	})
	require.Error(t, err2)
	require.NotEmpty(t, run2Order)
	assert.Equal(t, "c-healthy", run2Order[0], "least-recently-attempted healthy account must run first on retry")

	res, loadErr := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, loadErr)
	assert.True(t, res.Snapshot.Enabled("machine_flag"))
}

type blockingAuthConfig struct {
	gh.AuthConfig
	started chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (b *blockingAuthConfig) TokenForUser(_, _ string) (gh.Credential, error) {
	defer close(b.done)
	close(b.started)
	<-b.release
	return gh.Credential{Token: "gho_late"}, nil
}

func TestLookupStoredTokenTimeoutAndCancellation(t *testing.T) {
	t.Run("returns Canceled promptly while underlying lookup is blocked", func(t *testing.T) {
		auth := &blockingAuthConfig{
			started: make(chan struct{}),
			release: make(chan struct{}),
			done:    make(chan struct{}),
		}
		cfg := &ghmock.ConfigMock{
			AuthenticationFunc: func() gh.AuthConfig { return auth },
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := lookupStoredToken(ctx, cfg, "github.com", "github.com", "alice")
			errCh <- err
		}()

		select {
		case <-auth.started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for TokenForUser goroutine to start")
		}

		cancel()

		var lookupErr error
		select {
		case lookupErr = <-errCh:
		case <-time.After(2 * time.Second):
			t.Fatal("lookupStoredToken did not return promptly after cancellation")
		}
		require.ErrorIs(t, lookupErr, context.Canceled)

		select {
		case <-auth.done:
			t.Fatal("expected underlying TokenForUser to still be blocked when lookupStoredToken returned")
		default:
		}

		// Unblock and join the goroutine cleanly so -race finishes with zero leaks.
		close(auth.release)
		select {
		case <-auth.done:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked TokenForUser goroutine did not exit after release")
		}
	})

	t.Run("returns Canceled immediately without calling TokenForUser on canceled context", func(t *testing.T) {
		auth := &blockingAuthConfig{
			started: make(chan struct{}),
			release: make(chan struct{}),
			done:    make(chan struct{}),
		}
		cfg := &ghmock.ConfigMock{
			AuthenticationFunc: func() gh.AuthConfig { return auth },
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := lookupStoredToken(ctx, cfg, "github.com", "github.com", "alice")
		require.ErrorIs(t, err, context.Canceled)

		select {
		case <-auth.started:
			t.Fatal("TokenForUser must not be invoked when context is already canceled")
		default:
		}
	})
}

func TestRefreshSkipsInactiveAccountWhenAnyScopeFlagsAreLocallyOverridden(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
  acme.ghe.com:
    user: bob
    users:
      bob: {}
`)
	reg, err := NewRegistry(
		Definition{Name: "active_flag", Scope: ScopeActiveAccount, Remote: true},
		Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true, EnvVar: "GH_MACHINE_FLAG"},
	)
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"active_flag","is_enabled":true},{"name":"machine_flag","is_enabled":false}]}`))
	}))
	defer srv.Close()

	var lookedUpUsers []string
	require.NoError(t, Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          t.TempDir(),
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(map[string]string{"GH_MACHINE_FLAG": "1"}),
		Now:               time.Now,
		TokenLookup: func(_ context.Context, _, user string) (gh.Credential, error) {
			lookedUpUsers = append(lookedUpUsers, user)
			return gh.Credential{Token: "gho_" + user}, nil
		},
	}))
	assert.Equal(t, []string{"alice"}, lookedUpUsers)
}

func TestRefreshPreChecksWritableCacheDirBeforeCredentialsOrNetwork(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory mode test requires non-root Unix")
	}
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
`)
	reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
	require.NoError(t, err)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	lockPath := CachePath(cacheDir, srv.URL) + ".lock"
	ffDir := filepath.Dir(lockPath)
	require.NoError(t, os.MkdirAll(ffDir, 0o700))
	// Pre-create a writable lock file inside a read-only directory so TryLock
	// succeeds while creating any new temporary file in ffDir fails.
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	require.NoError(t, os.Chmod(ffDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(ffDir, 0o700) })

	var tokenLookups atomic.Int32
	err = Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               time.Now,
		TokenLookup: func(_ context.Context, _, _ string) (gh.Credential, error) {
			tokenLookups.Add(1)
			return gh.Credential{Token: "gho_alice"}, nil
		},
	})
	require.ErrorContains(t, err, "not writable")
	assert.Zero(t, tokenLookups.Load())
	assert.Zero(t, hits.Load())
}

func TestRefreshReChecksTokenExpiryAfterLookup(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
`)
	reg, err := NewRegistry(Definition{Name: "feature_alpha", Remote: true})
	require.NoError(t, err)

	now, nowFn := testClock(time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC))
	expiresAt := now.Add(time.Second)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	err = Refresh(t.Context(), RefreshOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		HTTPClient:        srv.Client(),
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
		TokenLookup: func(_ context.Context, _, _ string) (gh.Credential, error) {
			// Advance the clock across expiry while waiting on credential lookup.
			*now = now.Add(2 * time.Second)
			return gh.Credential{
				Token:        "gho_just_expired",
				RefreshToken: "ghr_refresh",
				ExpiresAt:    &expiresAt,
			}, nil
		},
	})
	require.ErrorContains(t, err, "is expired")
	assert.Zero(t, hits.Load())

	// Confirm no 1h auth_rejected entry was written and startup still needs refresh.
	cached, _, readErr := readCache(CachePath(cacheDir, srv.URL))
	require.NoError(t, readErr)
	assert.Empty(t, cached)
	res, loadErr := LoadFromCache(LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookup(nil),
		Now:               nowFn,
	})
	require.NoError(t, loadErr)
	assert.True(t, res.NeedsRefresh)
}

func TestLoadFromCacheFutureTimestampMarksOnlyAffectedAccountStale(t *testing.T) {
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice: {}
  acme.ghe.com:
    user: bob
    users:
      bob: {}
`)
	reg, err := NewRegistry(
		Definition{Name: "active_flag", Scope: ScopeActiveAccount, Remote: true},
		Definition{Name: "machine_flag", Scope: ScopeAnyAccount, Remote: true},
	)
	require.NoError(t, err)

	now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	cacheDir := t.TempDir()
	epGitHub, err := EndpointURL("github.com", "")
	require.NoError(t, err)
	epAcme, err := EndpointURL("acme.ghe.com", "")
	require.NoError(t, err)

	require.NoError(t, writeCache(CachePath(cacheDir, ""), map[AccountKey]cachedAccountEntry{
		{Host: "github.com", User: "alice"}: {
			Host:           "github.com",
			User:           "alice",
			Endpoint:       epGitHub,
			FetchedAt:      now.Add(-5 * time.Minute),
			RequestedFlags: []string{"active_flag", "machine_flag"},
			Status:         AccountStatusOK,
			Flags:          map[string]bool{"active_flag": true, "machine_flag": false},
		},
		{Host: "acme.ghe.com", User: "bob"}: {
			Host:           "acme.ghe.com",
			User:           "bob",
			Endpoint:       epAcme,
			FetchedAt:      now.Add(10 * time.Minute), // future timestamp
			RequestedFlags: []string{"active_flag", "machine_flag"},
			Status:         AccountStatusOK,
			Flags:          map[string]bool{"active_flag": false, "machine_flag": true},
		},
	}, nil))

	// Valid account (alice) is still served with no cache error, while future-dated bob triggers NeedsRefresh.
	res, loadErr := LoadFromCache(LoadOptions{
		Registry:  reg,
		Config:    cfg,
		CacheDir:  cacheDir,
		LookupEnv: envLookup(nil),
		Now:       func() time.Time { return now },
	})
	require.NoError(t, loadErr)
	assert.True(t, res.Snapshot.Enabled("active_flag"))
	assert.False(t, res.Snapshot.Enabled("machine_flag"))
	assert.True(t, res.NeedsRefresh)
}
