//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const sharingRetryWindow = 100 * time.Millisecond

var (
	renameFile = os.Rename
	removeFile = os.Remove
	nowFunc    = time.Now
	sleepFunc  = time.Sleep
)

func replace(oldPath, newPath string) error {
	return retryOnSharingViolation(func() error {
		return renameFile(oldPath, newPath)
	})
}

func removeTemp(path string) error {
	return retryOnSharingViolation(func() error {
		err := removeFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

func retryOnSharingViolation(op func() error) error {
	deadline := nowFunc().Add(sharingRetryWindow)
	for delay := time.Millisecond; ; delay *= 2 {
		err := op()
		if err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) &&
			!errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		remaining := deadline.Sub(nowFunc())
		if remaining <= 0 {
			return err
		}
		sleepFunc(min(delay, remaining))
	}
}
