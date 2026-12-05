//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func stubWindowsHooks(t *testing.T) *[]time.Duration {
	t.Helper()
	origRename := renameFile
	origRemove := removeFile
	origNow := nowFunc
	origSleep := sleepFunc

	clock := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	nowFunc = func() time.Time { return clock }
	sleepFunc = func(d time.Duration) {
		sleeps = append(sleeps, d)
		clock = clock.Add(d)
	}

	t.Cleanup(func() {
		renameFile = origRename
		removeFile = origRemove
		nowFunc = origNow
		sleepFunc = origSleep
	})
	return &sleeps
}

func TestReplaceRetriesTransientSharingAndAccessErrors(t *testing.T) {
	tests := []struct {
		name     string
		retryErr error
	}{
		{name: "ERROR_SHARING_VIOLATION", retryErr: windows.ERROR_SHARING_VIOLATION},
		{name: "ERROR_ACCESS_DENIED", retryErr: windows.ERROR_ACCESS_DENIED},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sleeps := stubWindowsHooks(t)
			attempts := 0
			renameFile = func(_, _ string) error {
				attempts++
				if attempts < 3 {
					return tt.retryErr
				}
				return nil
			}

			require.NoError(t, replace("old", "new"))
			assert.Equal(t, 3, attempts)
			assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, *sleeps)
		})
	}
}

func TestReplaceDoesNotRetryNonRetryableError(t *testing.T) {
	sleeps := stubWindowsHooks(t)
	attempts := 0
	renameFile = func(_, _ string) error {
		attempts++
		return windows.ERROR_FILE_NOT_FOUND
	}

	err := replace("old", "new")
	require.ErrorIs(t, err, windows.ERROR_FILE_NOT_FOUND)
	assert.Equal(t, 1, attempts)
	assert.Empty(t, *sleeps)
}

func TestRemoveTempRetriesSharingAndAccessErrors(t *testing.T) {
	tests := []struct {
		name     string
		retryErr error
	}{
		{name: "ERROR_SHARING_VIOLATION", retryErr: windows.ERROR_SHARING_VIOLATION},
		{name: "ERROR_ACCESS_DENIED", retryErr: windows.ERROR_ACCESS_DENIED},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sleeps := stubWindowsHooks(t)
			attempts := 0
			removeFile = func(_ string) error {
				attempts++
				if attempts < 3 {
					return tt.retryErr
				}
				return nil
			}

			require.NoError(t, removeTemp("tmp"))
			assert.Equal(t, 3, attempts)
			assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, *sleeps)
		})
	}
}

func TestWriteJoinsReplaceAndTempCleanupErrors(t *testing.T) {
	sleeps := stubWindowsHooks(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")

	var capturedTempPath string
	renameFile = func(oldPath, _ string) error {
		capturedTempPath = oldPath
		return errors.New("rename failed")
	}
	removeAttempts := 0
	removeFile = func(_ string) error {
		removeAttempts++
		return windows.ERROR_SHARING_VIOLATION
	}

	err := Write(target, []byte("data"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replace file: rename failed")
	assert.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
	assert.Greater(t, removeAttempts, 1)
	assert.NotEmpty(t, *sleeps)

	// Clean up the real temporary file left behind because removeFile was stubbed.
	if capturedTempPath != "" {
		_ = os.Remove(capturedTempPath)
	}
}
