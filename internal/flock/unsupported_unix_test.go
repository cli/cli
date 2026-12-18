//go:build !windows

package flock_test

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/cli/cli/v2/internal/flock"
	"github.com/stretchr/testify/assert"
)

func TestIsUnsupported(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "ENOTSUP", err: syscall.ENOTSUP, want: true},
		{name: "EOPNOTSUPP", err: syscall.EOPNOTSUPP, want: true},
		{name: "ENOSYS", err: syscall.ENOSYS, want: true},
		{name: "wrapped ENOSYS", err: fmt.Errorf("lock failed: %w", syscall.ENOSYS), want: true},
		{name: "ENOLCK", err: syscall.ENOLCK, want: false},
		{name: "wrapped ENOLCK", err: fmt.Errorf("lock failed: %w", syscall.ENOLCK), want: false},
		{name: "ErrLocked", err: flock.ErrLocked, want: false},
		{name: "permission denied", err: os.ErrPermission, want: false},
		{name: "read-only filesystem", err: syscall.EROFS, want: false},
		{name: "unrelated error", err: errors.New("boom"), want: false},
		{name: "nil error", err: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, flock.IsUnsupported(tt.err))
		})
	}
}
