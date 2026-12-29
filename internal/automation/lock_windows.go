//go:build windows

package automation

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile does nothing: no process of a run outlives metis-automation, so a
// note that is left never belongs to a run that goes on.
func lockFile(*os.File) error { return nil }

// lockExclusive takes the lock on an open file for this process. The error is
// errLocked when another process has it. Unlike lockFile it does lock, and
// others cannot read the locked byte, so it is not for a file with content.
func lockExclusive(file *os.File) error {
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLocked
	}
	if err != nil {
		return &os.PathError{Op: "lock", Path: file.Name(), Err: err}
	}
	return nil
}

// noteInUse reports false, for the same reason as lockFile.
func noteInUse(*os.File) (bool, error) { return false, nil }

// end has nothing to do, for the same reason as lockFile.
func (r runningRun) end(string, func(kill func()) bool) error { return nil }

// addGroup does nothing, for the same reason as lockFile.
func (n *runningRun) addGroup(int) error { return nil }
