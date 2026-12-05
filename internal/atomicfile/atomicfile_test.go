package atomicfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cli/cli/v2/internal/atomicfile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrite(t *testing.T) {
	t.Run("writes new file and cleans up temporary file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "state.json")

		require.NoError(t, atomicfile.Write(target, []byte(`{"ok":true}`)))

		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, `{"ok":true}`, string(got))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "state.json", entries[0].Name())
	})

	t.Run("replaces existing file atomically", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "state.json")
		require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))

		require.NoError(t, atomicfile.Write(target, []byte("new-content")))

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

		err := atomicfile.Write(target, []byte("data"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("cleans up temporary file when replace fails", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target-dir")
		require.NoError(t, os.Mkdir(target, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600))

		err := atomicfile.Write(target, []byte("data"))
		require.Error(t, err)

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "target-dir", entries[0].Name())
	})
}
