package ghcmd

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/featureflags"
	ghConfig "github.com/cli/go-gh/v2/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envLookupMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestIsFeatureFlagRefreshWorker(t *testing.T) {
	withAttempt := envLookupMap(map[string]string{featureFlagAttemptEnvVar: "attempt-123"})
	withoutAttempt := envLookupMap(nil)

	tests := []struct {
		name      string
		args      []string
		lookupEnv func(string) (string, bool)
		want      bool
	}{
		{name: "exact worker invocation with attempt marker", args: []string{"gh", "refresh-feature-flags"}, lookupEnv: withAttempt, want: true},
		{name: "command name without attempt marker falls through to Cobra", args: []string{"gh", "refresh-feature-flags"}, lookupEnv: withoutAttempt, want: false},
		{name: "whitespace attempt marker rejected", args: []string{"gh", "refresh-feature-flags"}, lookupEnv: envLookupMap(map[string]string{featureFlagAttemptEnvVar: "   "}), want: false},
		{name: "extra args rejected", args: []string{"gh", "refresh-feature-flags", "--help"}, lookupEnv: withAttempt, want: false},
		{name: "other command", args: []string{"gh", "pr", "list"}, lookupEnv: withAttempt, want: false},
		{name: "no args", args: []string{"gh"}, lookupEnv: withAttempt, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isFeatureFlagRefreshWorker(tt.args, tt.lookupEnv))
		})
	}
}

func TestIsGHDebugEnabled(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "unset", env: map[string]string{}, want: false},
		{name: "legacy DEBUG=1 ignored when GH_DEBUG is unset", env: map[string]string{"DEBUG": "1"}, want: false},
		{name: "GH_DEBUG empty", env: map[string]string{"GH_DEBUG": "", "DEBUG": "1"}, want: false},
		{name: "GH_DEBUG falsey", env: map[string]string{"GH_DEBUG": "0", "DEBUG": "1"}, want: false},
		{name: "GH_DEBUG=1", env: map[string]string{"GH_DEBUG": "1"}, want: true},
		{name: "GH_DEBUG=api", env: map[string]string{"GH_DEBUG": "api"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isGHDebugEnabled(envLookupMap(tt.env)))
		})
	}
}

func TestLoadFeatureFlagSnapshot(t *testing.T) {
	reg, err := featureflags.NewRegistry(featureflags.Definition{
		Name:   "demo_flag",
		Remote: true,
		EnvVar: "GH_DEMO_FLAG",
	})
	require.NoError(t, err)

	t.Run("skips lookup and refresh when skipRefresh is true", func(t *testing.T) {
		started := false
		snap, warnings, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:    reg,
			cacheDir:    t.TempDir(),
			skipRefresh: true,
			startRefresh: func(string) error {
				started = true
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.False(t, snap.Enabled("demo_flag"))
		assert.Empty(t, warnings)
		assert.False(t, started)
	})

	t.Run("empty default registry does not spawn refresh", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		started := false
		snap, warnings, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     featureflags.DefaultRegistry(),
			cfg:          cfg,
			cacheDir:     t.TempDir(),
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				started = true
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.False(t, snap.Enabled("demo_flag"))
		assert.Empty(t, warnings)
		assert.False(t, started)
	})

	t.Run("cold cache miss starts refresh with attempt ID and fresh cache skips start", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"demo_flag","is_enabled":true}]}`))
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		var capturedAttemptID string
		snap, warnings, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     cacheDir,
			serverURL:    srv.URL,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(attemptID string) error {
				capturedAttemptID = attemptID
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.False(t, snap.Enabled("demo_flag"))
		assert.Empty(t, warnings)
		assert.NotEmpty(t, capturedAttemptID)

		// Run the worker to populate cache.
		require.NoError(t, runFeatureFlagRefreshWorker(t.Context(), featureFlagWorkerOptions{
			registry:   reg,
			cfg:        cfg,
			cacheDir:   cacheDir,
			serverURL:  srv.URL,
			attemptID:  capturedAttemptID,
			httpClient: featureflags.NewHTTPClient("2.90.0"),
			lookupEnv:  envLookupMap(nil),
			now:        time.Now,
		}))

		// Subsequent startup reads fresh cache and does not start another worker.
		restarted := false
		snap, warnings, loadErr = loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     cacheDir,
			serverURL:    srv.URL,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				restarted = true
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.True(t, snap.Enabled("demo_flag"))
		assert.Empty(t, warnings)
		assert.False(t, restarted)
	})

	t.Run("CI skips spawning refresh worker", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		started := false
		snap, _, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     t.TempDir(),
			lookupEnv:    envLookupMap(map[string]string{"CI": "true"}),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				started = true
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.False(t, snap.Enabled("demo_flag"))
		assert.False(t, started)
	})

	t.Run("read-only cache directory skips spawning refresh worker", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("read-only directory mode test requires non-root Unix")
		}
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		roDir := filepath.Join(t.TempDir(), "readonly-cache")
		require.NoError(t, os.MkdirAll(roDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		started := false
		_, _, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     roDir,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				started = true
				return nil
			},
		})
		require.Error(t, loadErr)
		assert.False(t, started)
	})

	t.Run("worker start failure cancels cooldown so next invocation retries immediately", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		cacheDir := t.TempDir()
		startCalls := 0
		_, _, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     cacheDir,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				startCalls++
				return errors.New("exec failed")
			},
		})
		require.ErrorContains(t, loadErr, "exec failed")
		assert.Equal(t, 1, startCalls)

		// Because Cancel removed the cooldown marker, the very next startup retries.
		_, _, loadErr = loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     cacheDir,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				startCalls++
				return nil
			},
		})
		require.NoError(t, loadErr)
		assert.Equal(t, 2, startCalls)
	})

	t.Run("invalid env override returns warning without blocking command", func(t *testing.T) {
		_, warnings, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cacheDir:     t.TempDir(),
			lookupEnv:    envLookupMap(map[string]string{"GH_DEMO_FLAG": "not-a-bool"}),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				return nil
			},
		})
		require.NoError(t, loadErr)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "GH_DEMO_FLAG")
	})
}

func TestRunFeatureFlagRefreshWorkerSocketIsolationAndCooldown(t *testing.T) {
	reg, err := featureflags.NewRegistry(featureflags.Definition{Name: "demo_flag", Remote: true})
	require.NoError(t, err)

	t.Run("ignores configured http_unix_socket", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `http_unix_socket: /nonexistent/gh-worker-test.sock
hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		require.NoError(t, cfg.Write())

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"feature_flags":[{"name":"demo_flag","is_enabled":true}]}`))
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		require.NoError(t, runFeatureFlagRefreshWorker(t.Context(), featureFlagWorkerOptions{
			registry:   reg,
			cfg:        cfg,
			cacheDir:   cacheDir,
			serverURL:  srv.URL,
			httpClient: featureflags.NewHTTPClient("2.90.0"),
			lookupEnv:  envLookupMap(nil),
			now:        time.Now,
		}))

		res, loadErr := featureflags.LoadFromCache(featureflags.LoadOptions{
			Registry:          reg,
			Config:            cfg,
			CacheDir:          cacheDir,
			ServerURLOverride: srv.URL,
			LookupEnv:         envLookupMap(nil),
			Now:               time.Now,
		})
		require.NoError(t, loadErr)
		assert.True(t, res.Snapshot.Enabled("demo_flag"))
	})

	t.Run("records HTTP 503 failure under attempt ID so subsequent startup observes cooldown", func(t *testing.T) {
		cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		req, beginErr := featureflags.BeginRefresh(cacheDir, srv.URL)
		require.NoError(t, beginErr)
		require.NotNil(t, req)

		workerErr := runFeatureFlagRefreshWorker(t.Context(), featureFlagWorkerOptions{
			registry:   reg,
			cfg:        cfg,
			cacheDir:   cacheDir,
			serverURL:  srv.URL,
			attemptID:  req.AttemptID(),
			httpClient: featureflags.NewHTTPClient("2.90.0"),
			lookupEnv:  envLookupMap(nil),
			now:        time.Now,
		})
		require.ErrorContains(t, workerErr, "HTTP 503")
		assert.Equal(t, int32(1), hits.Load())

		started := false
		_, _, loadErr := loadFeatureFlagSnapshot(featureFlagStartupOptions{
			registry:     reg,
			cfg:          cfg,
			cacheDir:     cacheDir,
			serverURL:    srv.URL,
			lookupEnv:    envLookupMap(nil),
			now:          time.Now,
			beginRefresh: featureflags.BeginRefresh,
			startRefresh: func(string) error {
				started = true
				return nil
			},
		})
		require.ErrorContains(t, loadErr, "HTTP 503")
		assert.False(t, started)
	})

	t.Run("worker main logs stderr diagnostics only when GH_DEBUG is enabled", func(t *testing.T) {
		origReg := featureFlagRegistry
		featureFlagRegistry = func() *featureflags.Registry { return reg }
		t.Cleanup(func() { featureFlagRegistry = origReg })

		_, _ = config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		t.Setenv("LOCALAPPDATA", t.TempDir())
		t.Setenv("GH_HOST", "")
		t.Setenv("GH_TELEMETRY", "disabled")
		t.Setenv("CI", "")
		t.Setenv("GITHUB_ACTIONS", "")
		t.Setenv("BUILD_NUMBER", "")
		t.Setenv("RUN_ID", "")
		t.Setenv(featureflags.ServerURLEnvVar, "http://example.com")
		t.Setenv(featureFlagAttemptEnvVar, "")

		// Legacy DEBUG=1 alone must not print feature flag diagnostics.
		t.Setenv("GH_DEBUG", "")
		t.Setenv("DEBUG", "1")
		var quietStderr bytes.Buffer
		assert.Equal(t, exitError, runFeatureFlagRefreshWorkerMain(&quietStderr))
		assert.Empty(t, quietStderr.String())

		t.Setenv("GH_DEBUG", "1")
		var debugStderr bytes.Buffer
		assert.Equal(t, exitError, runFeatureFlagRefreshWorkerMain(&debugStderr))
		assert.Contains(t, debugStderr.String(), "must use https for non-loopback hosts")
	})

	t.Run("worker main records attempt failure and logs only under GH_DEBUG when config load fails", func(t *testing.T) {
		cacheRoot := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheRoot)
		t.Setenv("LOCALAPPDATA", cacheRoot)
		t.Setenv(featureflags.ServerURLEnvVar, "")

		cacheDir := ghConfig.CacheDir()
		req, beginErr := featureflags.BeginRefresh(cacheDir, "")
		require.NoError(t, beginErr)
		require.NotNil(t, req)
		t.Setenv(featureFlagAttemptEnvVar, req.AttemptID())

		origRead := ghConfig.Read
		ghConfig.Read = func(_ *ghConfig.Config) (*ghConfig.Config, error) {
			return nil, errors.New("malformed config.yml")
		}
		t.Cleanup(func() { ghConfig.Read = origRead })

		t.Setenv("GH_DEBUG", "")
		t.Setenv("DEBUG", "1")
		var quietStderr bytes.Buffer
		assert.Equal(t, exitError, runFeatureFlagRefreshWorkerMain(&quietStderr))
		assert.Empty(t, quietStderr.String())

		// Cooldown marker now holds the recorded config-load failure for this attempt.
		nextReq, nextErr := featureflags.BeginRefresh(cacheDir, "")
		assert.Nil(t, nextReq)
		require.ErrorContains(t, nextErr, "malformed config.yml")

		t.Setenv("GH_DEBUG", "1")
		var debugStderr bytes.Buffer
		assert.Equal(t, exitError, runFeatureFlagRefreshWorkerMain(&debugStderr))
		assert.Contains(t, debugStderr.String(), "feature flag refresh failed to load config")
		assert.Contains(t, debugStderr.String(), "malformed config.yml")
	})
}

func TestResolveWorkerExecutable(t *testing.T) {
	t.Run("rejects empty executable", func(t *testing.T) {
		_, err := resolveWorkerExecutable("")
		require.ErrorContains(t, err, "empty")
	})

	t.Run("resolves bare command name from PATH instead of CWD", func(t *testing.T) {
		pathDir := t.TempDir()
		cwdDir := t.TempDir()
		t.Chdir(cwdDir)

		name := "fake-gh-worker"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		pathBin := filepath.Join(pathDir, name)
		cwdBin := filepath.Join(cwdDir, name)
		require.NoError(t, os.WriteFile(pathBin, []byte("#!/bin/sh\n"), 0o700))
		require.NoError(t, os.WriteFile(cwdBin, []byte("#!/bin/sh\n"), 0o700))
		t.Setenv("PATH", pathDir)

		got, err := resolveWorkerExecutable(name)
		require.NoError(t, err)
		wantPath, err := filepath.EvalSymlinks(pathBin)
		require.NoError(t, err)
		gotReal, err := filepath.EvalSymlinks(got)
		require.NoError(t, err)
		assert.Equal(t, wantPath, gotReal)
	})

	t.Run("resolves relative executable path against CWD", func(t *testing.T) {
		cwdDir := t.TempDir()
		t.Chdir(cwdDir)

		rel := filepath.Join(".", "bin", "gh")
		got, err := resolveWorkerExecutable(rel)
		require.NoError(t, err)
		assert.True(t, filepath.IsAbs(got))
		want, err := filepath.Abs(rel)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestPrepareFeatureFlagWorkerEnv(t *testing.T) {
	cwdDir := t.TempDir()
	t.Chdir(cwdDir)
	physicalCWD, err := filepath.EvalSymlinks(cwdDir)
	require.NoError(t, err)

	wantAbs := func(t *testing.T, rel string) string {
		t.Helper()
		if runtime.GOOS == "windows" {
			abs, absErr := filepath.Abs(rel)
			require.NoError(t, absErr)
			return abs
		}
		return filepath.Join(physicalCWD, rel)
	}

	toMap := func(t *testing.T, entries []string) map[string]string {
		t.Helper()
		m := make(map[string]string, len(entries))
		for _, entry := range entries {
			k, v, ok := splitEnv(entry)
			require.True(t, ok)
			m[k] = v
		}
		return m
	}

	t.Run("strips raw auth tokens, sets presence marker, and absolutizes relative paths", func(t *testing.T) {
		parentEnv := []string{
			"PATH=/usr/bin",
			"GH_TOKEN=ghp_secret_1",
			"GITHUB_TOKEN=ghp_secret_2",
			"GH_ENTERPRISE_TOKEN=ghp_ent_1",
			"GITHUB_ENTERPRISE_TOKEN=ghp_ent_2",
			"GH_CONFIG_DIR=rel-config",
			"XDG_CONFIG_HOME=./rel-xdg-cfg",
			"XDG_CACHE_HOME=rel-cache",
			"HOME=rel-home",
			"TMPDIR=rel-tmp",
			featureFlagAttemptEnvVar + "=stale-attempt",
		}

		got, prepErr := prepareFeatureFlagWorkerEnv(parentEnv, "new-attempt-42")
		require.NoError(t, prepErr)
		envMap := toMap(t, got)

		assert.NotContains(t, envMap, "GH_TOKEN")
		assert.NotContains(t, envMap, "GITHUB_TOKEN")
		assert.NotContains(t, envMap, "GH_ENTERPRISE_TOKEN")
		assert.NotContains(t, envMap, "GITHUB_ENTERPRISE_TOKEN")
		assert.Equal(t, "new-attempt-42", envMap[featureFlagAttemptEnvVar])
		assert.Equal(t, "1", envMap[featureFlagEnvTokenMarker])

		assert.Equal(t, wantAbs(t, "rel-config"), envMap["GH_CONFIG_DIR"])
		assert.Equal(t, wantAbs(t, "./rel-xdg-cfg"), envMap["XDG_CONFIG_HOME"])
		assert.Equal(t, wantAbs(t, "rel-cache"), envMap["XDG_CACHE_HOME"])
		if runtime.GOOS != "windows" {
			assert.Equal(t, wantAbs(t, "rel-home"), envMap["HOME"])
			assert.Equal(t, wantAbs(t, "rel-tmp"), envMap["TMPDIR"])
		}

		// Verify workerLookupEnv preserves active-account env-token exclusion without any secret.
		lookup := workerLookupEnv(envLookupMap(envMap))
		assert.True(t, featureflags.HasActiveEnvToken(lookup))
	})

	t.Run("omits env token marker when only enterprise token or no token was set", func(t *testing.T) {
		parentEnv := []string{
			"GH_ENTERPRISE_TOKEN=ghp_ent_only",
			featureFlagEnvTokenMarker + "=1",
		}
		got, prepErr := prepareFeatureFlagWorkerEnv(parentEnv, "attempt-7")
		require.NoError(t, prepErr)
		envMap := toMap(t, got)
		assert.NotContains(t, envMap, "GH_ENTERPRISE_TOKEN")
		assert.NotContains(t, envMap, featureFlagEnvTokenMarker)
		assert.Equal(t, "attempt-7", envMap[featureFlagAttemptEnvVar])
	})

	t.Run("lowercase gh_token on Unix does not set env token marker", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("case-sensitive env keys apply on Unix")
		}
		got, prepErr := prepareFeatureFlagWorkerEnv([]string{"gh_token=unrelated"}, "attempt-9")
		require.NoError(t, prepErr)
		envMap := toMap(t, got)
		assert.NotContains(t, envMap, featureFlagEnvTokenMarker)
	})

	t.Run("resolves relative paths with .. against physical working directory through symlinked CWD", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinked CWD test requires Unix symlinks")
		}
		base := t.TempDir()
		realParent := filepath.Join(base, "real")
		deepDir := filepath.Join(realParent, "deep")
		siblingDir := filepath.Join(realParent, "valid")
		require.NoError(t, os.MkdirAll(deepDir, 0o700))
		require.NoError(t, os.MkdirAll(siblingDir, 0o700))

		linkPath := filepath.Join(base, "link")
		require.NoError(t, os.Symlink(deepDir, linkPath))
		t.Chdir(linkPath)
		// Simulate a shell setting logical PWD to the symlink path.
		t.Setenv("PWD", linkPath)

		got, prepErr := prepareFeatureFlagWorkerEnv([]string{
			"GH_CONFIG_DIR=../valid",
			"HOME=../valid",
			"TMPDIR=../valid",
		}, "attempt-sym")
		require.NoError(t, prepErr)
		envMap := toMap(t, got)

		wantSibling, err := filepath.EvalSymlinks(siblingDir)
		require.NoError(t, err)
		assert.Equal(t, wantSibling, envMap["GH_CONFIG_DIR"])
		assert.Equal(t, wantSibling, envMap["HOME"])
		assert.Equal(t, wantSibling, envMap["TMPDIR"])
	})
}

func splitEnv(entry string) (string, string, bool) {
	for i := range len(entry) {
		if entry[i] == '=' {
			return entry[:i], entry[i+1:], true
		}
	}
	return "", "", false
}
