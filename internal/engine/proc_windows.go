//go:build windows

package engine

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// prepare gives the engine a console of its own, hidden. A console sends
// CTRL+C, CTRL+BREAK and CTRL_CLOSE_EVENT to every process attached to it,
// and duckdb.exe ends at once on CTRL+BREAK and on a closed window. It would
// then die at the same time as metis gets the signal, and metis serve could
// take that for a crash. With its own console only metis stops it: by
// closing stdin, by killing it, or through the job object when metis dies.
func prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}

var job struct {
	once sync.Once
	h    windows.Handle // 0 when the job could not be made
}

// jobHandle returns a job object that kills its processes when its last
// handle closes. metis holds the only handle and never closes it, so the
// job dies with metis, however metis ends: CTRL+C, a closed console, End
// task in Task Scheduler, or taskkill /F without /T.
func jobHandle() windows.Handle {
	job.once.Do(func() {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			_ = windows.CloseHandle(h)
			return
		}
		job.h = h
	})
	return job.h
}

// tie puts p into metis's job object. Processes p starts later join the job
// too. It is best effort: without the job the engine still ends when its
// stdin closes, only not in the middle of a query.
func tie(p *os.Process) {
	j := jobHandle()
	if j == 0 {
		return
	}
	// metis holds a handle to the child, so its pid cannot be reused yet.
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		return
	}
	_ = windows.AssignProcessToJobObject(j, h)
	_ = windows.CloseHandle(h)
}
