//go:build !windows

package atomicfile_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cli/cli/v2/internal/atomicfile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteMaxBasenameLength(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, strings.Repeat("a", 255))

	require.NoError(t, atomicfile.Write(target, []byte("ok")))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(got))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, strings.Repeat("a", 255), entries[0].Name())
}

func TestWritePreservesOpenReaderAcrossReplacement(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "snapshot.json")
	require.NoError(t, atomicfile.Write(target, []byte("old-snapshot")))

	openReader, err := os.Open(target)
	require.NoError(t, err)
	defer openReader.Close()

	require.NoError(t, atomicfile.Write(target, []byte("new-snapshot")))

	oldBytes, err := io.ReadAll(openReader)
	require.NoError(t, err)
	assert.Equal(t, "old-snapshot", string(oldBytes))

	newBytes, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "new-snapshot", string(newBytes))
}
