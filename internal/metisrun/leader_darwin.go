package metisrun

import (
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// LeaderStart returns when the process pid started, in a form to compare with
// an earlier value: the same process always gives the same text, and a later
// process with the same number gives another one, also after a reboot. With the
// id from Options.Started it tells whether a process group is still led by that
// metis run. The error is os.ErrProcessDone when there is no such process.
func LeaderStart(pid int) (string, error) {
	// SysctlKinfoProc reports a process that is gone as an I/O error, which
	// cannot be told from a real one. The slice is just empty.
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return "", fmt.Errorf("read the start of process %d: %w", pid, err)
	}
	if len(processes) == 0 {
		return "", fmt.Errorf("read the start of process %d: %w", pid, os.ErrProcessDone)
	}
	start := processes[0].Proc.P_starttime
	// In microseconds since 1970, so no boot id is needed.
	return strconv.FormatInt(start.Nano()/1000, 10), nil
}
