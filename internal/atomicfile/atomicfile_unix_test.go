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

func TestWriteResolvesSymlinkParentWithDotDot(t *testing.T) {
	base := t.TempDir()
	realParent := filepath.Join(base, "real")
	deepDir := filepath.Join(realParent, "deep")
	validDir := filepath.Join(realParent, "valid")
	require.NoError(t, os.MkdirAll(deepDir, 0o700))
	require.NoError(t, os.MkdirAll(validDir, 0o700))

	linkPath := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(deepDir, linkPath))

	// Build base/link/../valid/state.json without filepath.Join cleaning "..".
	// Lexical filepath.Dir would resolve to base/valid (missing), whereas
	// symlink-aware parent resolution creates the temp file in base/real/valid.
	sep := string(filepath.Separator)
	target := linkPath + sep + ".." + sep + "valid" + sep + "state.json"

	require.NoError(t, atomicfile.Write(target, []byte("via-symlink-parent")))

	got, err := os.ReadFile(filepath.Join(validDir, "state.json"))
	require.NoError(t, err)
	assert.Equal(t, "via-symlink-parent", string(got))

	entries, err := os.ReadDir(validDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "state.json", entries[0].Name())
}
