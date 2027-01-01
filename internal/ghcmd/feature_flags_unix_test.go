//go:build !windows

package ghcmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/cli/cli/v2/internal/keyring"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testModeEnvVar      = "GH_FF_UNIX_TEST_MODE"
	testServerURLEnvVar = "GH_FF_UNIX_TEST_SERVER_URL"
	testCacheDirEnvVar  = "GH_FF_UNIX_TEST_CACHE_DIR"
	testParentPIDFile   = "GH_FF_UNIX_TEST_PARENT_PID_FILE"
)

func TestMain(m *testing.M) {
	switch os.Getenv(testModeEnvVar) {
	case "parent":
		os.Exit(runUnixDetachTestParent())
	case "worker":
		if isFeatureFlagRefreshWorker(os.Args, os.LookupEnv) {
			os.Exit(runUnixDetachTestWorker())
		}
	}
	os.Exit(m.Run())
}

func runUnixDetachTestParent() int {
	pidFile := os.Getenv(testParentPIDFile)
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write parent pid: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve executable: %v\n", err)
		return 1
	}
	if err := os.Setenv(testModeEnvVar, "worker"); err != nil {
		fmt.Fprintf(os.Stderr, "set worker mode: %v\n", err)
		return 1
	}
	if err := startFeatureFlagRefresh(exe, "unix-sigpipe-attempt"); err != nil {
		fmt.Fprintf(os.Stderr, "start detached worker: %v\n", err)
		return 1
	}
	// Exit immediately so any parent-owned stdout/stderr pipe breaks before
	// the detached worker writes diagnostics and saves the cache.
	return 0
}

func runUnixDetachTestWorker() int {
	pidRaw, err := os.ReadFile(os.Getenv(testParentPIDFile))
	if err != nil {
		return 2
	}
	parentPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil {
		return 3
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(parentPID, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Write more than a typical Unix pipe buffer to stdout and stderr after the
	// parent has exited. With cmd.Stdout/Stderr set to nil (OS null device) this
	// succeeds; io.Discard pipes would terminate the process with SIGPIPE.
	burst := strings.Repeat("detached-worker-diagnostic-line\n", 4096)
	if _, err := os.Stderr.WriteString(burst); err != nil {
		return 4
	}
	if _, err := os.Stdout.WriteString(burst); err != nil {
		return 5
	}

	// Isolate from the developer's OS keyring.
	keyring.MockInit()

	cfg, err := config.NewConfig()
	if err != nil {
		return 6
	}
	reg, err := featureflags.NewRegistry(featureflags.Definition{Name: "detached_flag", Remote: true})
	if err != nil {
		return 7
	}
	if err := runFeatureFlagRefreshWorker(context.Background(), featureFlagWorkerOptions{
		registry:   reg,
		cfg:        cfg,
		cacheDir:   os.Getenv(testCacheDirEnvVar),
		serverURL:  os.Getenv(testServerURLEnvVar),
		attemptID:  os.Getenv(featureFlagAttemptEnvVar),
		httpClient: featureflags.NewHTTPClient("2.90.0"),
		lookupEnv:  func(string) (string, bool) { return "", false },
		now:        time.Now,
	}); err != nil {
		return 8
	}
	return 0
}

func TestDetachedWorkerSurvivesParentExitAndWritesStderrWithoutSIGPIPE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gho_detached_alice" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"feature_flags":[{"name":"detached_flag","is_enabled":true}]}`))
	}))
	defer srv.Close()

	baseDir := t.TempDir()
	cfgDir := filepath.Join(baseDir, "config")
	cacheDir := filepath.Join(baseDir, "cache")
	pidFile := filepath.Join(baseDir, "parent.pid")
	require.NoError(t, os.MkdirAll(cfgDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.yml"), []byte("version: 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "hosts.yml"), []byte("github.com:\n    user: alice\n    users:\n        alice:\n            oauth_token: gho_detached_alice\n"), 0o600))

	exe, err := os.Executable()
	require.NoError(t, err)

	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(),
		testModeEnvVar+"=parent",
		testServerURLEnvVar+"="+srv.URL,
		testCacheDirEnvVar+"="+cacheDir,
		testParentPIDFile+"="+pidFile,
		"GH_CONFIG_DIR="+cfgDir,
		"GH_HOST=",
		"CI=",
		"GITHUB_ACTIONS=",
		"BUILD_NUMBER=",
		"RUN_ID=",
		"GH_TOKEN=",
		"GITHUB_TOKEN=",
		"GH_ENTERPRISE_TOKEN=",
		"GITHUB_ENTERPRISE_TOKEN=",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "parent helper failed: %s", string(out))

	// Wait for the detached child to finish writing after the parent exited.
	cachePath := featureflags.CachePath(cacheDir, srv.URL)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(cachePath); statErr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	_, err = os.Stat(cachePath)
	require.NoError(t, err, "detached worker did not persist cache after parent exited")

	reg, err := featureflags.NewRegistry(featureflags.Definition{Name: "detached_flag", Remote: true})
	require.NoError(t, err)
	cfg, _ := config.NewIsolatedTestConfig(t, `hosts:
  github.com:
    user: alice
    users:
      alice:
        oauth_token: gho_detached_alice
`)
	res, err := featureflags.LoadFromCache(featureflags.LoadOptions{
		Registry:          reg,
		Config:            cfg,
		CacheDir:          cacheDir,
		ServerURLOverride: srv.URL,
		LookupEnv:         envLookupMap(nil),
		Now:               time.Now,
	})
	require.NoError(t, err)
	assert.True(t, res.Snapshot.Enabled("detached_flag"))
	assert.False(t, res.NeedsRefresh)
}
