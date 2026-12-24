package metisrun

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// LeaderStart returns when the process pid started, in a form to compare with
// an earlier value: the same process always gives the same text, and a later
// process with the same number gives another one, also after a reboot. With the
// id from Options.Started it tells whether a process group is still led by that
// metis run. The error is os.ErrProcessDone when there is no such process.
func LeaderStart(pid int) (string, error) {
	// The start is counted from the boot, so it needs the boot it belongs to.
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read the boot id: %w", err)
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	// ESRCH means that the process ended after the file was opened.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", fmt.Errorf("read the start of process %d: %w", pid, os.ErrProcessDone)
	}
	if err != nil {
		return "", fmt.Errorf("read the start of process %d: %w", pid, err)
	}
	// The name of the program is the second field, in parentheses. It can hold
	// spaces and parentheses itself, so only its last one is a safe mark.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	// starttime is field 22 in proc_pid_stat(5), and fields begins with field 3.
	// It counts in steps of 10 ms, far less than Linux needs to go through all
	// process numbers and use the same one again.
	const startTime = 22 - 3
	if len(fields) <= startTime {
		return "", fmt.Errorf("read the start of process %d: unexpected content %q", pid, stat)
	}
	return fmt.Sprintf("%s/%s", bytes.TrimSpace(bootID), fields[startTime]), nil
}
