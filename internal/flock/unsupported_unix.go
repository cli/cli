//go:build !windows

package flock

import (
	"errors"
	"syscall"
)

// IsUnsupported reports whether err indicates that the filesystem does not
// support advisory file locking. ENOLCK is deliberately excluded because on
// Linux flock(2) it can indicate kernel lock-table exhaustion on a filesystem
// that supports locking.
func IsUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOSYS)
}
