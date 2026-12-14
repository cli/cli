//go:build !windows

package detach

import "syscall"

// sysProcAttr returns SysProcAttr configured to place the child in its own
// process group so that terminal signals delivered to the parent's group
// (SIGINT, SIGHUP) are not forwarded to the child.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
