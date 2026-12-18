package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrite(t *testing.T) {
	t.Run("writes new file and cleans up temporary file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "state.json")

		require.NoError(t, Write(target, []byte(`{"ok":true}`)))

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, `{"ok":true}`, string(got))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "state.json", entries[0].Name())
	})

	t.Run("writes relative filename in current directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		require.NoError(t, Write("state.json", []byte("relative")))

		got, err := os.ReadFile(filepath.Join(dir, "state.json"))
		require.NoError(t, err)
		assert.Equal(t, "relative", string(got))
	})

	t.Run("replaces existing file atomically", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "state.json")
		require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))

		require.NoError(t, Write(target, []byte("new-content")))

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "new-content", string(got))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "state.json", entries[0].Name())
	})

	t.Run("returns error when parent directory does not exist", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "missing", "state.json")

		err := Write(target, []byte("data"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("cleans up temporary file when replace fails", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target-dir")
		require.NoError(t, os.Mkdir(target, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600))

		err := Write(target, []byte("data"))
		require.Error(t, err)

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "target-dir", entries[0].Name())
	})
}

type failingTempFile struct {
	*os.File
	writeErr error
	syncErr  error
	closeErr error
}

func (f *failingTempFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.File.Write(p)
}

func (f *failingTempFile) Sync() error {
	if f.syncErr != nil {
		return f.syncErr
	}
	return f.File.Sync()
}

func (f *failingTempFile) Close() error {
	// Close the underlying handle first so temp-file removal succeeds on Windows.
	closeErr := f.File.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return closeErr
}

func TestWriteTempFileFailuresPreserveDestinationAndCleanup(t *testing.T) {
	writeBoom := errors.New("write boom")
	syncBoom := errors.New("sync boom")
	closeBoom := errors.New("close boom")

	tests := []struct {
		name       string
		writeErr   error
		syncErr    error
		closeErr   error
		wantErr    error
		wantPrefix string
	}{
		{
			name:       "write failure",
			writeErr:   writeBoom,
			wantErr:    writeBoom,
			wantPrefix: "write temporary file:",
		},
		{
			name:       "sync failure",
			syncErr:    syncBoom,
			wantErr:    syncBoom,
			wantPrefix: "sync temporary file:",
		},
		{
			name:       "close failure",
			closeErr:   closeBoom,
			wantErr:    closeBoom,
			wantPrefix: "close temporary file:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origCreateTemp := createTemp
			t.Cleanup(func() { createTemp = origCreateTemp })

			dir := t.TempDir()
			target := filepath.Join(dir, "state.json")
			require.NoError(t, os.WriteFile(target, []byte("original-contents"), 0o600))

			var createdTempPath string
			createTemp = func(dir, pattern string) (tempFile, error) {
				f, err := os.CreateTemp(dir, pattern)
				if err != nil {
					return nil, err
				}
				createdTempPath = f.Name()
				return &failingTempFile{
					File:     f,
					writeErr: tt.writeErr,
					syncErr:  tt.syncErr,
					closeErr: tt.closeErr,
				}, nil
			}

			err := Write(target, []byte("replacement-contents"))
			require.ErrorIs(t, err, tt.wantErr)
			require.ErrorContains(t, err, tt.wantPrefix)

			got, readErr := os.ReadFile(target)
			require.NoError(t, readErr)
			assert.Equal(t, "original-contents", string(got))

			require.NotEmpty(t, createdTempPath)
			_, statErr := os.Stat(createdTempPath)
			require.ErrorIs(t, statErr, os.ErrNotExist)

			entries, readDirErr := os.ReadDir(dir)
			require.NoError(t, readDirErr)
			require.Len(t, entries, 1)
			assert.Equal(t, "state.json", entries[0].Name())
		})
	}
}
