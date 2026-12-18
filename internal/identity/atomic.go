package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/cli/cli/v2/internal/flock"
)

const lockTimeout = 30 * time.Second

// acquireLock takes an advisory exclusive lock via internal/flock on lockPath,
// creating parent directories if needed.
func acquireLock(ctx context.Context, lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating lock directory: %w", err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	_, unlock, err := flock.Lock(lockCtx, lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquiring identity store lock: %w", err)
	}
	return unlock, nil
}

// writeFileAtomic writes data to targetPath via a temporary file in the same
// directory (resolving parent symlinks) followed by an atomic rename.
func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	parentDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return err
	}
	if resolvedDir, err := filepath.EvalSymlinks(parentDir); err == nil {
		targetPath = filepath.Join(resolvedDir, filepath.Base(targetPath))
		parentDir = resolvedDir
	}

	tmp, err := os.CreateTemp(parentDir, ".atomic-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameAtomic(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type fileSnapshot struct {
	path    string
	existed bool
	data    []byte
	perm    os.FileMode
}

func captureSnapshot(path string) (fileSnapshot, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return fileSnapshot{path: path, existed: false}, nil
	}
	if err != nil {
		return fileSnapshot{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{
		path:    path,
		existed: true,
		data:    data,
		perm:    info.Mode().Perm(),
	}, nil
}

func restoreSnapshots(snaps []fileSnapshot) error {
	var errs []error
	for _, s := range slices.Backward(snaps) {
		if !s.existed {
			if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("rollback remove %s: %w", s.path, err))
			}
			continue
		}
		perm := s.perm
		if perm == 0 {
			perm = 0o600
		}
		if err := writeFileAtomic(s.path, s.data, perm); err != nil {
			errs = append(errs, fmt.Errorf("rollback restore %s: %w", s.path, err))
		}
	}
	return errors.Join(errs...)
}
