package ghcmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/cli/cli/v2/internal/gh/ghtelemetry"
	"github.com/cli/cli/v2/pkg/cmdutil"
	ghConfig "github.com/cli/go-gh/v2/pkg/config"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMainPopulatesFeatureFlagsBeforeRootCommandConstruction(t *testing.T) {
	reg, err := featureflags.NewRegistry(featureflags.Definition{
		Name:   "root_ctor_flag",
		Remote: true,
	})
	require.NoError(t, err)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"root_ctor_flag","is_enabled":true}]}`))
	}))
	defer srv.Close()

	cfg, _ := config.NewIsolatedTestConfig(t, `version: 1
telemetry: disabled
hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)

	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)
	t.Setenv("GH_NO_UPDATE_NOTIFIER", "1")
	t.Setenv("GH_TELEMETRY", "disabled")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("GH_DEBUG", "")
	t.Setenv("DEBUG", "")
	t.Setenv("CI", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("BUILD_NUMBER", "")
	t.Setenv("RUN_ID", "")
	t.Setenv(featureflags.ServerURLEnvVar, srv.URL)
	t.Setenv(featureFlagAttemptEnvVar, "")

	// Warm the cache via the worker first so Main() sees a fresh cache with 0 extra network hits.
	require.NoError(t, runFeatureFlagRefreshWorker(t.Context(), featureFlagWorkerOptions{
		registry:   reg,
		cfg:        cfg,
		cacheDir:   ghConfig.CacheDir(),
		serverURL:  srv.URL,
		httpClient: featureflags.NewHTTPClient("2.90.0"),
		lookupEnv:  envLookupMap(nil),
		now:        time.Now,
	}))
	require.Equal(t, int32(1), hits.Load())

	origReg := featureFlagRegistry
	origNewCmdRoot := newCmdRoot
	origArgs := os.Args
	t.Cleanup(func() {
		featureFlagRegistry = origReg
		newCmdRoot = origNewCmdRoot
		os.Args = origArgs
	})

	featureFlagRegistry = func() *featureflags.Registry { return reg }
	var observedEnabled bool
	newCmdRoot = func(f *cmdutil.Factory, _ ghtelemetry.InvocationRecorder, _, _ string) (*cobra.Command, error) {
		observedEnabled = f.FeatureFlags.Enabled("root_ctor_flag")
		return &cobra.Command{
			Use: "gh",
			RunE: func(*cobra.Command, []string) error {
				return nil
			},
		}, nil
	}
	os.Args = []string{"gh"}

	code := Main()
	assert.Equal(t, exitOK, code)
	assert.True(t, observedEnabled, "Factory.FeatureFlags must be populated before root.NewCmdRoot runs")
	assert.Equal(t, int32(1), hits.Load(), "Main() with a fresh cache must not trigger another HTTP request")
}

func TestMainFeatureFlagErrorsOnlyLogUnderGHDebug(t *testing.T) {
	reg, err := featureflags.NewRegistry(featureflags.Definition{
		Name:   "debug_diag_flag",
		Remote: true,
		EnvVar: "GH_DEBUG_DIAG_FLAG",
	})
	require.NoError(t, err)

	_, _ = config.NewIsolatedTestConfig(t, `version: 1
telemetry: disabled
hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_alice
`)

	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)
	t.Setenv("GH_NO_UPDATE_NOTIFIER", "1")
	t.Setenv("GH_TELEMETRY", "disabled")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("CI", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("BUILD_NUMBER", "")
	t.Setenv("RUN_ID", "")
	t.Setenv(featureflags.ServerURLEnvVar, "http://example.com")
	t.Setenv(featureFlagAttemptEnvVar, "")
	t.Setenv("GH_DEBUG_DIAG_FLAG", "not-a-bool")

	origReg := featureFlagRegistry
	origNewCmdRoot := newCmdRoot
	origArgs := os.Args
	t.Cleanup(func() {
		featureFlagRegistry = origReg
		newCmdRoot = origNewCmdRoot
		os.Args = origArgs
	})

	featureFlagRegistry = func() *featureflags.Registry { return reg }
	newCmdRoot = func(_ *cmdutil.Factory, _ ghtelemetry.InvocationRecorder, _, _ string) (*cobra.Command, error) {
		return &cobra.Command{
			Use: "gh",
			RunE: func(*cobra.Command, []string) error {
				return nil
			},
		}, nil
	}
	os.Args = []string{"gh"}

	runMainCapturingStderr := func(t *testing.T) (exitCode, string) {
		t.Helper()
		r, w, pipeErr := os.Pipe()
		require.NoError(t, pipeErr)
		origStderr := os.Stderr
		os.Stderr = w
		defer func() { os.Stderr = origStderr }()

		code := Main()
		require.NoError(t, w.Close())
		out, readErr := io.ReadAll(r)
		require.NoError(t, readErr)
		require.NoError(t, r.Close())
		return code, string(out)
	}

	// Legacy DEBUG=1 alone must stay quiet for feature-flag diagnostics.
	t.Setenv("GH_DEBUG", "")
	t.Setenv("DEBUG", "1")
	code, quietErrOut := runMainCapturingStderr(t)
	assert.Equal(t, exitOK, code)
	assert.Empty(t, quietErrOut)

	t.Setenv("GH_DEBUG", "1")
	code, debugErrOut := runMainCapturingStderr(t)
	assert.Equal(t, exitOK, code)
	assert.Contains(t, debugErrOut, "GH_DEBUG_DIAG_FLAG")
	assert.Contains(t, debugErrOut, "must use https for non-loopback hosts")

	// Calling `gh refresh-feature-flags` without the internal attempt marker
	// flows through normal root command dispatch rather than the hidden worker.
	t.Setenv("GH_DEBUG", "")
	t.Setenv(featureFlagAttemptEnvVar, "")
	reachedRoot := false
	newCmdRoot = func(_ *cmdutil.Factory, _ ghtelemetry.InvocationRecorder, _, _ string) (*cobra.Command, error) {
		reachedRoot = true
		return &cobra.Command{
			Use:  "gh",
			Args: cobra.ArbitraryArgs,
			RunE: func(*cobra.Command, []string) error {
				return nil
			},
		}, nil
	}
	os.Args = []string{"gh", "refresh-feature-flags"}
	code, _ = runMainCapturingStderr(t)
	assert.Equal(t, exitOK, code)
	assert.True(t, reachedRoot, "refresh-feature-flags without internal attempt marker must reach normal Cobra dispatch")
}
