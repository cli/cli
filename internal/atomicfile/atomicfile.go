// Package atomicfile replaces files without exposing partial contents.
package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Write replaces path with data after writing, syncing, and closing a temporary
// file in the same directory. The parent directory must already exist.
func Write(path string, data []byte) (retErr error) {
	// Use a short fixed prefix rather than embedding the destination basename so
	// valid near-255-byte filenames do not fail with ENAMETOOLONG.
	file, err := os.CreateTemp(filepath.Dir(path), ".atomic-*")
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
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	closed = true
	if err := replace(tempPath, path); err != nil {
		return fmt.Errorf("replace file: %w", err)
	}
	renamed = true
	return nil
}
