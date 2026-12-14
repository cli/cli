//go:build windows

package detach

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sysProcAttr returns SysProcAttr configured to place the child in its own
// process group so that console signals (Ctrl+C) delivered to the parent's
// group are not forwarded to the child, and to suppress any console window
// for the child and its descendants.
//
// CREATE_NO_WINDOW is preferred over DETACHED_PROCESS here: DETACHED_PROCESS
// removes the console entirely, which causes any console-subsystem descendant
// (e.g. tzutil.exe invoked transitively to resolve the local IANA timezone)
// to allocate a fresh conhost window, producing a visible flash on every gh
// invocation. CREATE_NO_WINDOW gives the child a non-visible console that
// descendants can inherit, avoiding the flash.
//
// When the parent runs in a job object that allows it, the child also breaks
// away from the job, so that it is not terminated when the job is closed (for
// example, when a tool that ran gh is stopped).
func sysProcAttr() *syscall.SysProcAttr {
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if canBreakAwayFromJob() {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	return &syscall.SysProcAttr{CreationFlags: flags}
}

// canBreakAwayFromJob reports whether the job object the current process is
// immediately associated with allows child processes to break away from it.
//
// Requesting a breakaway that the job does not allow makes process creation
// fail with ERROR_ACCESS_DENIED, so the flag must only be set when allowed.
// With nested jobs, only the immediate job decides whether a child may break
// away, and the child then leaves every job up the chain until one that does
// not allow breakaway (see [Nested Jobs]). Passing a NULL handle queries that
// immediate job.
//
// [Nested Jobs]: https://learn.microsoft.com/en-us/windows/win32/procthread/nested-jobs
func canBreakAwayFromJob() bool {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	err := windows.QueryInformationJobObject(
		0,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	)
	if err != nil {
		return false
	}
	return info.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK != 0
}
