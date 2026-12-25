package metisrun

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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
	fields, err := statFields(pid)
	if err != nil {
		return "", fmt.Errorf("read the start of process %d: %w", pid, err)
	}
	// It counts in steps of 10 ms, far less than Linux needs to go through all
	// process numbers and use the same one again.
	return fmt.Sprintf("%s/%s", bytes.TrimSpace(bootID), fields[statStartTime]), nil
}

// Places in the result of statFields. It begins with field 3 of
// proc_pid_stat(5), so each is 3 less than the number of the field there.
const (
	statState     = 0
	statGroup     = 2
	statStartTime = 19
)

// statFields returns the fields of /proc/<pid>/stat after the name of the
// program. The error is os.ErrProcessDone when there is no such process.
func statFields(pid int) ([][]byte, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	// ESRCH means that the process ended after the file was opened.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return nil, os.ErrProcessDone
	}
	if err != nil {
		return nil, err
	}
	// The name of the program is the second field, in parentheses. It can hold
	// spaces and parentheses itself, so only its last one is a safe mark.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) <= statStartTime {
		return nil, fmt.Errorf("unexpected content %q", stat)
	}
	return fields, nil
}

// liveMembers returns the ids of the processes in a process group, without
// zombies.
func liveMembers(group int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list process group %d: %w", group, err)
	}
	var members []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue // not a process
		}
		fields, err := statFields(pid)
		// /proc can be mounted so that it hides the processes of other users.
		// A run is never one of them.
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, fs.ErrPermission) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list process group %d: process %d: %w", group, pid, err)
		}
		state := string(fields[statState])
		if string(fields[statGroup]) == strconv.Itoa(group) && state != "Z" && state != "X" {
			members = append(members, pid)
		}
	}
	return members, nil
}

// anyHasOpen reports whether one of members has the file at path open. The
// group is needed only on macOS.
func anyHasOpen(_ int, members []int, path string) (bool, error) {
	file, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	var failed error
	for _, pid := range members {
		open, err := hasOpen(pid, file)
		if open {
			return true, nil
		}
		failed = errors.Join(failed, err)
	}
	return false, failed
}

// hasOpen reports whether the process pid has file open.
func hasOpen(pid int, file fs.FileInfo) (bool, error) {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		// This follows the link to the open file itself, so a file that was
		// renamed is found too, and another one with the same path is not.
		opened, err := os.Stat(filepath.Join(dir, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // closed in the meantime
		}
		if err != nil {
			return false, err
		}
		if os.SameFile(opened, file) {
			return true, nil
		}
	}
	return false, nil
}
