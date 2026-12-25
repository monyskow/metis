package metisrun

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// lsofProgram is a part of macOS. The full path, because the PATH of a
	// background service can lack /usr/sbin.
	lsofProgram = "/usr/sbin/lsof"

	// lsofLimit is far more than lsof needs, but it can hang on a network drive
	// that does not answer.
	lsofLimit = 5 * time.Second

	// stateZombie is SZOMB in sys/proc.h.
	stateZombie = 5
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

// liveMembers returns the ids of the processes in a process group, without
// zombies.
func liveMembers(group int) ([]int, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", group)
	if err != nil {
		return nil, fmt.Errorf("list process group %d: %w", group, err)
	}
	var members []int
	for _, process := range processes {
		if process.Proc.P_stat != stateZombie {
			members = append(members, int(process.Proc.P_pid))
		}
	}
	return members, nil
}

// anyHasOpen reports whether one of members, the processes of group, has the
// file at path open.
func anyHasOpen(group int, members []int, path string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), lsofLimit)
	defer cancel()
	return lsofFindsMember(ctx, lsofProgram, group, members, path)
}

// lsofFindsMember is anyHasOpen with the given lsof. lsof ends with the same
// code when it finds nothing and when it fails, so both are an error here.
func lsofFindsMember(ctx context.Context, lsof string, group int, members []int, path string) (bool, error) {
	// -a: in the group and with the file open. -t: only the process ids.
	cmd := exec.CommandContext(ctx, lsof, "-a", "-g", strconv.Itoa(group), "-t", "--", path)
	cmd.WaitDelay = time.Second
	found, err := cmd.Output()
	if ctx.Err() != nil {
		return false, fmt.Errorf("%s: %w", lsof, ctx.Err())
	}
	if err != nil {
		return false, fmt.Errorf("%s found nothing or failed: %w", lsof, err)
	}
	for _, field := range strings.Fields(string(found)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return false, fmt.Errorf("%s: unexpected output %q", lsof, found)
		}
		if slices.Contains(members, pid) {
			return true, nil
		}
	}
	return false, nil
}
