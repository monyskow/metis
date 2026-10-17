//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// killChildrenOnExit puts metis into a job object that kills every process
// in it when its last handle closes. Windows does not end child processes
// with their parent; this does. Every process metis starts joins the job at
// creation, and so does every process those start (a .shell command of
// duckdb), with no window in which one could escape. metis holds the only
// handle and never closes it, so the job ends with metis, however metis
// ends: CTRL+C, a closed console, End task in Task Scheduler, or taskkill /F
// without /T.
//
// A metis already in a job (Task Scheduler, a CI runner) gets a nested job:
// Windows 8 and later allow that. BREAKAWAY_OK lets the browser opener leave
// the job (startOutsideJob).
func killChildrenOnExit() error {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK,
		},
	}
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(h)
		return fmt.Errorf("set up job object: %w", err)
	}
	if err := windows.AssignProcessToJobObject(h, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(h)
		return fmt.Errorf("join job object: %w", err)
	}
	// h stays open until metis exits; closing it would kill metis.
	return nil
}

// startOutsideJob starts a program that must outlive metis: the browser
// opener, which may start the browser itself. When an outer job forbids
// leaving it, the program starts inside metis's job; a browser it starts
// then closes with metis.
func startOutsideJob(name string, args ...string) (*exec.Cmd, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
	if err := cmd.Start(); err == nil {
		return cmd, nil
	}
	cmd = exec.Command(name, args...)
	return cmd, cmd.Start()
}
