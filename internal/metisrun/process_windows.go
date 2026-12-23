//go:build windows

package metisrun

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var allocConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole")

// setUp makes sure that every run ends with this process and can be asked to
// end.
func setUp() error {
	if err := joinJob(); err != nil {
		return err
	}
	return ensureConsole()
}

// joinJob puts this process into a job object that kills every process in it
// when its last handle closes. Every metis run and its DuckDB processes join
// the job at creation. This process holds the only handle and never closes
// it, so the job ends with it, also when it is killed. The job object metis
// run makes for DuckDB (cmd/metis, job_windows.go) nests in this one.
func joinJob() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("set up job object: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("join job object: %w", err)
	}
	return nil
}

// ensureConsole gives this process a console if it has none, as in a Windows
// service. CTRL+BREAK travels only through a console that the sender and
// metis run share. In a terminal the one that is there is used.
func ensureConsole() error {
	ok, _, err := allocConsole.Call()
	// Access denied means that there is a console already.
	if ok == 0 && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("create console: %w", err)
	}
	return nil
}

// isolate puts metis run into a process group of its own, which is what
// CTRL+BREAK is sent to. It also keeps CTRL+C in a terminal away from the
// run: only metis-automation gets it and decides.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// askToEnd sends CTRL+BREAK to metis run. DuckDB does not get it, because
// metis run gives it a console of its own.
func askToEnd(cmd *exec.Cmd) error {
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid))
}

// killLeftovers has nothing to do: the job object of metis run ends DuckDB and
// every other process it leaves behind.
func killLeftovers(int) {}
