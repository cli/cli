// Package atomicfile replaces files without exposing partial contents.
package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type tempFile interface {
	Name() string
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

var createTemp = func(dir, pattern string) (tempFile, error) {
	return os.CreateTemp(dir, pattern)
}

// Write replaces path with data after writing, syncing, and closing a temporary
// file in the same directory. The parent directory must already exist.
func Write(path string, data []byte) (retErr error) {
	// Resolve symlinks on the parent directory only (not the target filename)
	// without lexically cleaning ".." first, so paths like base/link/../valid/file
	// create the temporary file in the real destination directory on the same mount.
	dir, _ := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve parent directory: %w", err)
	}

	// Use a short fixed prefix rather than embedding the destination basename so
	// valid near-255-byte filenames do not fail with ENAMETOOLONG.
	file, err := createTemp(resolvedDir, ".atomic-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tempPath := file.Name()
	renamed := false
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		if !renamed {
			if rmErr := removeTemp(tempPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("remove temporary file: %w", rmErr))
			}
		}
	}()

	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	closed = true
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := replace(tempPath, path); err != nil {
		return fmt.Errorf("replace file: %w", err)
	}
	renamed = true
	return nil
}
