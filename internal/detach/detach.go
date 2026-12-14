// Package detach starts gh subprocesses that keep running independently of the process that started them.
package detach

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Command returns an *exec.Cmd that runs executable with args as a detached process.
//
// The child is placed in its own process group (and on Windows, is given a hidden console), so signals sent to the
// parent's process group, such as Ctrl+C, do not reach it. It also runs from os.TempDir() so that it does not hold
// on to the parent's working directory.
//
// The caller is responsible for configuring stdio, starting the command, and either waiting for it or releasing it.
func Command(executable string, args ...string) *exec.Cmd {
	// Resolve the executable to an absolute path before changing the child's working directory. Without this, a
	// relative path (e.g. from GH_PATH) would be resolved against cmd.Dir at Start time and fail to spawn.
	if abs, err := filepath.Abs(executable); err == nil {
		executable = abs
	}

	cmd := exec.Command(executable, args...)

	// Only change the working directory when we have an absolute executable path so that the child can still be
	// found.
	if filepath.IsAbs(executable) {
		cmd.Dir = os.TempDir()
	}

	cmd.SysProcAttr = sysProcAttr()
	return cmd
}
