package config

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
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
	logPath := authCfg.refreshLogFilePath()

	_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)
	_, _, err = authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)

	entries := readRefreshLog(t, logPath)
	attempt := []string{"start", "preflight", "exchange_start", "exchange", "end"}
	require.Equal(t, append(attempt, attempt...), refreshLogEvents(entries))
	start := entries[0]
	require.Equal(t, "github.com", start.Host)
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

func TestRefreshLogKeptAfterSuccessfulRefresh(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	logPath := authCfg.refreshLogFilePath()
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

	tests := []struct {
		name      string
		log       string
		lockErr   error
		wantEvent string
		wantAge   bool
	}{
		{
			name:      "when an earlier attempt was cut short",
			log:       `{"time":"` + twoHoursAgo + `","event":"exchange_start"}` + "\n",
			wantEvent: "exchange_start",
			wantAge:   true,
		},
		{
			name:      "when the last line cannot be parsed",
			log:       "not json\n",
			wantEvent: "unknown",
		},
		{
			name:    "without checking when the lock is not held",
			log:     `{"time":"` + twoHoursAgo + `","event":"exchange_start"}` + "\n",
			lockErr: flock.ErrTimeout,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authCfg := newTestAuthConfig(t)
			loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
			logPath := authCfg.refreshLogFilePath()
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

func TestRefreshLogTrimmedWhenTooLarge(t *testing.T) {
	authCfg := newTestAuthConfig(t)
	loginRefreshableWithExpiry(t, authCfg, "github.com", "test-user", "old-access", "old-refresh", time.Now().Add(-time.Hour), false)
	logPath := authCfg.refreshLogFilePath()
	line := `{"event":"end","outcome":"exchange_failed","error":"` + strings.Repeat("x", 100) + `"}` + "\n"
	require.NoError(t, os.WriteFile(logPath, []byte(strings.Repeat(line, 2*refreshLogMaxSize/len(line))), 0600))
	authCfg.SetTokenRefresher(failingRefresher())

	_, _, err := authCfg.ActiveTokenWithRefresh("github.com")
	require.Error(t, err)

	info, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Less(t, info.Size(), int64(refreshLogMaxSize))
	// Trimming cuts at a line boundary, so every line still parses, and the newest attempt is kept.
	entries := readRefreshLog(t, logPath)
	require.Equal(t, []string{"start", "preflight", "exchange_start", "exchange", "end"}, refreshLogEvents(entries)[len(entries)-5:])
}
