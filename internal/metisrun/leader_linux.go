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
	statThreads   = 17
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
		if string(fields[statGroup]) == strconv.Itoa(group) && isLive(fields) {
			members = append(members, pid)
		}
	}
	return members, nil
}

// isLive reports whether a process still has a thread that runs. fields are
// those of statFields.
func isLive(fields [][]byte) bool {
	state := string(fields[statState])
	if state != "Z" && state != "X" {
		return true
	}
	// The state is that of the main thread only. It can be gone while others are
	// still ending, and until the last one the files stay open and locked. A
	// zombie counts as one thread, and 0 means that it is being reaped.
	threads := string(fields[statThreads])
	return threads != "0" && threads != "1"
}

// anyHasOpen reports whether one of members has the file at path open. The
// group is needed only on macOS.
func anyHasOpen(_ int, members []int, path string) (bool, error) {
	// The links in /proc name the file itself, not a symbolic link to it.
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	file, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	var failed error
	for _, pid := range members {
		open, err := hasOpen(fmt.Sprintf("/proc/%d/fd", pid), filepath.Base(path), file)
		if open {
			return true, nil
		}
		failed = errors.Join(failed, err)
	}
	return false, failed
}

// hasOpen reports whether a process has file, which is called name, open. dir
// is the /proc/<pid>/fd of the process. A descriptor that cannot be read does
// not hide the file on another one: its error is returned only when no
// descriptor is the file.
func hasOpen(dir, name string, file fs.FileInfo) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var failed error
	for _, entry := range entries {
		open, err := isFile(filepath.Join(dir, entry.Name()), name, file)
		if open {
			return true, nil
		}
		// ErrNotExist: closed in the meantime.
		if !errors.Is(err, fs.ErrNotExist) {
			failed = errors.Join(failed, err)
		}
	}
	return false, failed
}

// isFile reports whether link, a descriptor in /proc, is file, which is called
// name.
func isFile(link, name string, file fs.FileInfo) (bool, error) {
	// Stat asks the server of a network drive, and hangs when it does not
	// answer. Reading the link does not, so Stat is only for a file that can be
	// the right one.
	target, err := os.Readlink(link)
	if err != nil || filepath.Base(target) != name {
		return false, err
	}
	opened, err := os.Stat(link)
	if err != nil {
		return false, err
	}
	return os.SameFile(opened, file), nil
}
