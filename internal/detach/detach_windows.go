//go:build windows

package detach

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// SysProcAttr returns attributes that place a child in its own process group so
// console signals (Ctrl+C) delivered to the parent's group are not forwarded to
// the child, and suppress a visible console window for it and its descendants.
//
// CREATE_NO_WINDOW is preferred over DETACHED_PROCESS because DETACHED_PROCESS
// removes the console entirely, causing console-subsystem descendants (such as
// tzutil.exe) to allocate a briefly visible conhost window on every `gh`
// invocation. CREATE_NO_WINDOW gives the child a hidden console that
// descendants can inherit.
func SysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
}
