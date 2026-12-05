package ghcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cli/cli/v2/internal/build"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/detach"
	"github.com/cli/cli/v2/internal/featureflags"
	"github.com/cli/cli/v2/internal/gh"
	ghConfig "github.com/cli/go-gh/v2/pkg/config"
	"github.com/cli/safeexec"
)

const (
	featureFlagRefreshCommand = "refresh-feature-flags"
	featureFlagAttemptEnvVar  = "GH_INTERNAL_FEATURE_FLAG_ATTEMPT_ID"
	featureFlagEnvTokenMarker = "GH_INTERNAL_FEATURE_FLAG_ENV_TOKEN"
)

// featureFlagRegistry returns the active flag registry. Tests may override it
// to exercise startup and worker wiring while DefaultRegistry stays empty.
var featureFlagRegistry = featureflags.DefaultRegistry

// isGHDebugEnabled checks GH_DEBUG exclusively without falling back to the
// legacy DEBUG environment variable.
func isGHDebugEnabled(lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	debugValue, ok := lookupEnv("GH_DEBUG")
	if !ok {
		return false
	}
	switch debugValue {
	case "false", "0", "no", "":
		return false
	default:
		return true
	}
}

// isFeatureFlagRefreshWorker reports whether this process is an internal
// detached feature-flag refresh worker. Requiring the internal attempt marker
// alongside the hidden command name prevents hijacking a user alias or
// extension named `refresh-feature-flags`.
func isFeatureFlagRefreshWorker(args []string, lookupEnv func(string) (string, bool)) bool {
	if len(args) != 2 || args[1] != featureFlagRefreshCommand {
		return false
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	attemptID, ok := lookupEnv(featureFlagAttemptEnvVar)
	return ok && strings.TrimSpace(attemptID) != ""
}

func workerLookupEnv(base func(string) (string, bool)) func(string) (string, bool) {
	if base == nil {
		base = os.LookupEnv
	}
	if v, ok := base(featureFlagEnvTokenMarker); !ok || v != "1" {
		return base
	}
	// Preserve active-account env-token exclusion without inheriting raw tokens.
	return func(key string) (string, bool) {
		if key == "GH_TOKEN" {
			return "1", true
		}
		return base(key)
	}
}

func runFeatureFlagRefreshWorkerMain(stderr io.Writer) exitCode {
	hasGHDebug := isGHDebugEnabled(os.LookupEnv)
	serverURL := os.Getenv(featureflags.ServerURLEnvVar)
	cacheDir := ghConfig.CacheDir()
	attemptID := os.Getenv(featureFlagAttemptEnvVar)

	cfg, cfgErr := config.NewConfig()
	if cfgErr != nil {
		if attemptID != "" {
			_ = featureflags.RecordRefreshFailure(cacheDir, serverURL, attemptID, cfgErr)
		}
		if hasGHDebug {
			fmt.Fprintf(stderr, "feature flag refresh failed to load config: %v\n", cfgErr)
		}
		return exitError
	}

	err := runFeatureFlagRefreshWorker(context.Background(), featureFlagWorkerOptions{
		registry:   featureFlagRegistry(),
		cfg:        cfg,
		cacheDir:   cacheDir,
		serverURL:  serverURL,
		attemptID:  attemptID,
		appVersion: build.Version,
		lookupEnv:  workerLookupEnv(os.LookupEnv),
	})
	if err != nil {
		if hasGHDebug {
			fmt.Fprintf(stderr, "feature flag refresh failed: %v\n", err)
		}
		return exitError
	}
	return exitOK
}

type featureFlagWorkerOptions struct {
	registry    *featureflags.Registry
	cfg         gh.Config
	cacheDir    string
	serverURL   string
	attemptID   string
	appVersion  string
	httpClient  *http.Client
	lookupEnv   func(string) (string, bool)
	now         func() time.Time
	tokenLookup func(ctx context.Context, host, user string) (gh.Credential, error)
}

func runFeatureFlagRefreshWorker(ctx context.Context, opts featureFlagWorkerOptions) error {
	client := opts.httpClient
	if client == nil {
		client = featureflags.NewHTTPClient(opts.appVersion)
	}
	err := featureflags.Refresh(ctx, featureflags.RefreshOptions{
		Registry:          opts.registry,
		Config:            opts.cfg,
		CacheDir:          opts.cacheDir,
		ServerURLOverride: opts.serverURL,
		HTTPClient:        client,
		LookupEnv:         opts.lookupEnv,
		Now:               opts.now,
		TokenLookup:       opts.tokenLookup,
	})
	if err != nil {
		if opts.attemptID != "" {
			return errors.Join(err, featureflags.RecordRefreshFailure(opts.cacheDir, opts.serverURL, opts.attemptID, err))
		}
		return err
	}
	return nil
}

func resolveWorkerExecutable(executable string) (string, error) {
	if strings.TrimSpace(executable) == "" {
		return "", errors.New("feature flag worker executable path is empty")
	}
	isBareName := !strings.ContainsRune(executable, '/') &&
		!strings.ContainsRune(executable, os.PathSeparator) &&
		filepath.VolumeName(executable) == ""
	if isBareName {
		found, err := safeexec.LookPath(executable)
		if err != nil {
			return "", fmt.Errorf("resolve feature flag worker executable %q on PATH: %w", executable, err)
		}
		executable = found
	}
	abs, err := filepath.Abs(executable)
	if err != nil {
		return "", fmt.Errorf("resolve absolute feature flag worker path: %w", err)
	}
	return abs, nil
}

func buildFeatureFlagRefreshCommand(executable, attemptID string, env []string) (*exec.Cmd, error) {
	resolvedExe, err := resolveWorkerExecutable(executable)
	if err != nil {
		return nil, err
	}
	workerEnv, err := prepareFeatureFlagWorkerEnv(env, attemptID)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(resolvedExe, featureFlagRefreshCommand)
	// Leave stdin, stdout, and stderr nil so os/exec connects them directly to
	// the OS null device instead of parent-drained pipes (io.Discard). Pipes
	// would cause Unix SIGPIPE termination if the detached worker writes to
	// stderr after a short-lived parent exits.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = detach.SysProcAttr()
	cmd.Env = workerEnv
	return cmd, nil
}

func startFeatureFlagRefresh(executable, attemptID string) error {
	cmd, err := buildFeatureFlagRefreshCommand(executable, attemptID, os.Environ())
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func isWorkerPathEnvVar(key string) bool {
	if envKeyEqual(key, "GH_CONFIG_DIR") ||
		envKeyEqual(key, "XDG_CONFIG_HOME") ||
		envKeyEqual(key, "XDG_CACHE_HOME") {
		return true
	}
	if runtime.GOOS == "windows" {
		return envKeyEqual(key, "USERPROFILE") ||
			envKeyEqual(key, "AppData") ||
			envKeyEqual(key, "LocalAppData")
	}
	return envKeyEqual(key, "HOME") || envKeyEqual(key, "TMPDIR")
}

// prepareFeatureFlagWorkerEnv strips raw GitHub auth token variables, records a
// non-secret presence marker when GH_TOKEN/GITHUB_TOKEN was active, absolutizes
// relative config/cache/home directory env vars against the physical working
// directory before switching cmd.Dir to os.TempDir(), and sets the attempt ID.
func prepareFeatureFlagWorkerEnv(env []string, attemptID string) ([]string, error) {
	out := make([]string, 0, len(env)+2)
	hadActiveEnvToken := false

	var (
		physicalWD    string
		physicalWDErr error
		wdResolved    bool
	)
	getPhysicalWD := func() (string, error) {
		if !wdResolved {
			wdResolved = true
			wd, err := os.Getwd()
			if err != nil {
				physicalWDErr = fmt.Errorf("determine working directory for feature flag worker: %w", err)
				return "", physicalWDErr
			}
			resolved, err := filepath.EvalSymlinks(wd)
			if err != nil {
				physicalWDErr = fmt.Errorf("resolve working directory symlinks for feature flag worker: %w", err)
				return "", physicalWDErr
			}
			physicalWD = resolved
		}
		return physicalWD, physicalWDErr
	}

	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		switch {
		case envKeyEqual(key, "GH_TOKEN"), envKeyEqual(key, "GITHUB_TOKEN"):
			if val != "" {
				hadActiveEnvToken = true
			}
			continue
		case envKeyEqual(key, "GH_ENTERPRISE_TOKEN"), envKeyEqual(key, "GITHUB_ENTERPRISE_TOKEN"):
			continue
		case envKeyEqual(key, featureFlagAttemptEnvVar), envKeyEqual(key, featureFlagEnvTokenMarker):
			continue
		case isWorkerPathEnvVar(key):
			if val != "" && !filepath.IsAbs(val) {
				if runtime.GOOS == "windows" {
					// filepath.Abs delegates to Win32 GetFullPathNameW, handling
					// relative, drive-relative (C:rel), and drive-rooted (\cfg) paths.
					abs, err := filepath.Abs(val)
					if err != nil {
						return nil, fmt.Errorf("resolve relative %s for feature flag worker: %w", key, err)
					}
					val = abs
				} else {
					wd, err := getPhysicalWD()
					if err != nil {
						return nil, fmt.Errorf("resolve relative %s for feature flag worker: %w", key, err)
					}
					val = filepath.Join(wd, val)
				}
			}
			out = append(out, key+"="+val)
		default:
			out = append(out, entry)
		}
	}

	if attemptID != "" {
		out = append(out, featureFlagAttemptEnvVar+"="+attemptID)
	}
	if hadActiveEnvToken {
		out = append(out, featureFlagEnvTokenMarker+"=1")
	}
	return out, nil
}

type featureFlagStartupOptions struct {
	registry     *featureflags.Registry
	cfg          gh.Config
	cacheDir     string
	serverURL    string
	skipRefresh  bool
	lookupEnv    func(string) (string, bool)
	now          func() time.Time
	beginRefresh func(cacheDir, serverURL string) (*featureflags.RefreshRequest, error)
	startRefresh func(attemptID string) error
}

func loadFeatureFlagSnapshot(opts featureFlagStartupOptions) (featureflags.Snapshot, []string, error) {
	if opts.skipRefresh || opts.registry == nil {
		return featureflags.Snapshot{}, nil, nil
	}

	res, loadErr := featureflags.LoadFromCache(featureflags.LoadOptions{
		Registry:          opts.registry,
		Config:            opts.cfg,
		CacheDir:          opts.cacheDir,
		ServerURLOverride: opts.serverURL,
		LookupEnv:         opts.lookupEnv,
		Now:               opts.now,
	})
	if !res.NeedsRefresh {
		return res.Snapshot, res.Warnings, loadErr
	}

	beginFn := opts.beginRefresh
	if beginFn == nil {
		beginFn = featureflags.BeginRefresh
	}
	request, requestErr := beginFn(opts.cacheDir, opts.serverURL)
	if request == nil {
		return res.Snapshot, res.Warnings, errors.Join(loadErr, requestErr)
	}

	startErr := opts.startRefresh(request.AttemptID())
	var cancelErr error
	if startErr != nil {
		cancelErr = request.Cancel()
	}
	return res.Snapshot, res.Warnings, errors.Join(loadErr, requestErr, startErr, cancelErr)
}
