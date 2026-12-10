package config

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/internal/flock"
	"github.com/cli/cli/v2/internal/gh"
	ghmock "github.com/cli/cli/v2/internal/gh/mock"
	"github.com/stretchr/testify/require"
)

func failingRefresher() *ghmock.TokenRefresherMock {
	return &ghmock.TokenRefresherMock{
		RefreshFunc: func(string, string) (gh.RefreshableCredential, error) {
			return gh.RefreshableCredential{}, errors.New("connection reset")
		},
	}
}

func readRefreshLog(t *testing.T, path string) []refreshLogEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return parseRefreshLog(t, data)
}

func parseRefreshLog(t *testing.T, data []byte) []refreshLogEntry {
	t.Helper()
	var entries []refreshLogEntry
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var entry refreshLogEntry
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &entry))
		entries = append(entries, entry)
	}
	require.NoError(t, scanner.Err())
	return entries
}

// enableRefreshLog points the refresh log of authCfg at a file in a temporary directory and returns its path.
func enableRefreshLog(t *testing.T, authCfg *AuthConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), refreshLogFile)
	authCfg.cfg.Set([]string{refreshLogPathKey}, path)
	return path
}

func refreshLogEvents(entries []refreshLogEntry) []string {
	events := make([]string, 0, len(entries))
	for _, entry := range entries {
		events = append(events, entry.Event)
	}
	return events
}

func TestRefreshLogRecordsFailedRefresh(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	authCfg.SetTokenRefresher(failingRefresher())
	authCfg.SetTelemetryCommand("gh api")
	logPath := enableRefreshLog(t, authCfg)

	_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)
	_, _, err = authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)

	entries := readRefreshLog(t, logPath)
	attempt := []string{"start", "preflight", "exchange_start", "exchange", "end"}
	require.Equal(t, append(attempt, attempt...), refreshLogEvents(entries))
	start := entries[0]
	require.Equal(t, "gh api", start.Command)
	require.NotEmpty(t, start.Version)
	require.Equal(t, "held", start.Lock)
	require.NotNil(t, start.ExpiresIn)
	require.Less(t, *start.ExpiresIn, int64(0))
	require.Equal(t, "connection reset", entries[3].Error)
	require.Equal(t, "exchange_failed", entries[4].Outcome)
	// The second attempt follows a finished one, so it reports nothing as cut short.
	require.Empty(t, entries[5].InterruptedEvent)

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), "old-access")
	require.NotContains(t, string(data), "old-refresh")
}

func TestRefreshLogRecordsReloadFailure(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	authCfg.SetTokenRefresher(failingRefresher())
	authCfg.reloadConfig = func() error { return errors.New("reload failed") }
	logPath := enableRefreshLog(t, authCfg)
	cutShort := `{"time":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","event":"exchange_start"}` + "\n"
	require.NoError(t, os.WriteFile(logPath, []byte(cutShort), 0600))

	_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	entries := parseRefreshLog(t, data[len(cutShort):])
	require.Equal(t, []string{"start", "end"}, refreshLogEvents(entries))
	require.Equal(t, "exchange_start", entries[0].InterruptedEvent)
	require.Equal(t, "reload_failed", entries[1].Outcome)
	require.Equal(t, "could not reload configuration: reload failed", entries[1].Error)
}

func TestRefreshLogPath(t *testing.T) {
	earlier := `{"event":"end","outcome":"done"}` + "\n"
	tests := []struct {
		name    string
		env     string
		config  string
		setup   func(t *testing.T, dir string)
		wantLog string
	}{
		{
			name: "off when no path is set",
		},
		{
			name:   "in an existing directory",
			config: "logs",
			setup: func(t *testing.T, dir string) {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "logs"), 0700))
			},
			wantLog: filepath.Join("logs", refreshLogFile),
		},
		{
			name:    "at a new file",
			config:  "custom.log",
			wantLog: "custom.log",
		},
		{
			name:   "appended to an existing file",
			config: "existing.log",
			setup: func(t *testing.T, dir string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "existing.log"), []byte(earlier), 0600))
			},
			wantLog: "existing.log",
		},
		{
			name:    "from the environment variable over the configuration",
			env:     "env.log",
			config:  "config.log",
			wantLog: "env.log",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, dir)
			}
			authCfg := newTestAuthConfig(t)
			authCfg.getenv = func(key string) string {
				if key == refreshLogPathEnv && tt.env != "" {
					return filepath.Join(dir, tt.env)
				}
				return ""
			}
			if tt.config != "" {
				authCfg.cfg.Set([]string{refreshLogPathKey}, filepath.Join(dir, tt.config))
			}
			loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
			authCfg.SetTokenRefresher(failingRefresher())
			_, statErr := os.Stat(filepath.Join(dir, tt.wantLog))
			existed := tt.wantLog != "" && statErr == nil

			_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
			require.Error(t, err)

			if tt.wantLog == "" {
				require.Empty(t, dirFiles(t, dir))
				return
			}
			require.Equal(t, []string{tt.wantLog}, dirFiles(t, dir))
			data, err := os.ReadFile(filepath.Join(dir, tt.wantLog))
			require.NoError(t, err)
			if existed {
				require.True(t, bytes.HasPrefix(data, []byte(earlier)))
				data = data[len(earlier):]
			}
			require.Equal(t, []string{"start", "preflight", "exchange_start", "exchange", "end"}, refreshLogEvents(parseRefreshLog(t, data)))
		})
	}
}

// dirFiles returns the paths, relative to dir, of the files under dir.
func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		files = append(files, rel)
		return err
	}))
	return files
}

func TestRefreshLogKeptAfterSuccessfulRefresh(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	logPath := enableRefreshLog(t, authCfg)
	earlier := `{"event":"end","outcome":"exchange_failed"}` + "\n"
	require.NoError(t, os.WriteFile(logPath, []byte(earlier), 0600))
	authCfg.SetTokenRefresher(renewingRefresher())

	_, status, err := authCfg.ActiveTokenWithRefresh("github.com")

	require.NoError(t, err)
	require.Equal(t, gh.RefreshStatusDone, status)
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(data), earlier))
	entries := parseRefreshLog(t, data[len(earlier):])
	require.Equal(t, []string{"start", "preflight", "exchange_start", "exchange", "persist_start", "persist", "end"}, refreshLogEvents(entries))
	require.Equal(t, "done", entries[len(entries)-1].Outcome)
	require.NotContains(t, string(data), "new-access")
	require.NotContains(t, string(data), "new-refresh")
}

func TestRefreshLogReportsInterruptedAttempt(t *testing.T) {
	twoHoursAgo := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	cutShort := `{"time":"` + twoHoursAgo + `","event":"exchange_start"}` + "\n"
	ended := `{"event":"end","outcome":"done"}` + "\n"

	tests := []struct {
		name      string
		log       string
		lockErr   error
		wantEvent string
		wantAge   bool
	}{
		{
			name:      "when an earlier attempt was cut short",
			log:       cutShort,
			wantEvent: "exchange_start",
			wantAge:   true,
		},
		{
			name:      "at the end of a log longer than the part read",
			log:       strings.Repeat(ended, 2*refreshLogTailSize/len(ended)) + cutShort,
			wantEvent: "exchange_start",
			wantAge:   true,
		},
		{
			name:      "when the last line cannot be parsed",
			log:       "not json\n",
			wantEvent: "unknown",
		},
		{
			name:      "when the lock is not held",
			log:       cutShort,
			lockErr:   flock.ErrTimeout,
			wantEvent: "exchange_start",
			wantAge:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authCfg := newTestAuthConfig(t)
			loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
			logPath := enableRefreshLog(t, authCfg)
			require.NoError(t, os.WriteFile(logPath, []byte(tt.log), 0600))
			authCfg.acquireRefreshLock = func(context.Context, string) (func(), error) {
				return func() {}, tt.lockErr
			}
			authCfg.SetTokenRefresher(failingRefresher())

			_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
			require.Error(t, err)

			data, err := os.ReadFile(logPath)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(string(data), tt.log))
			start := parseRefreshLog(t, data[len(tt.log):])[0]
			require.Equal(t, "start", start.Event)
			require.Equal(t, tt.wantEvent, start.InterruptedEvent)
			if tt.wantAge {
				require.NotNil(t, start.InterruptedAge)
				require.GreaterOrEqual(t, *start.InterruptedAge, (2 * time.Hour).Milliseconds())
			} else {
				require.Nil(t, start.InterruptedAge)
			}
		})
	}
}
