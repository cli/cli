//go:build windows

package flock_test

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/cli/cli/v2/internal/flock"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/windows"
)

func TestIsUnsupported(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "ERROR_NOT_SUPPORTED", err: windows.ERROR_NOT_SUPPORTED, want: true},
		{name: "ERROR_INVALID_FUNCTION", err: windows.ERROR_INVALID_FUNCTION, want: true},
		{name: "wrapped ERROR_NOT_SUPPORTED", err: fmt.Errorf("lock failed: %w", windows.ERROR_NOT_SUPPORTED), want: true},
		{name: "ErrLocked", err: flock.ErrLocked, want: false},
		{name: "permission denied", err: os.ErrPermission, want: false},
		{name: "unrelated error", err: errors.New("boom"), want: false},
		{name: "nil error", err: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, flock.IsUnsupported(tt.err))
		})
	}
}
