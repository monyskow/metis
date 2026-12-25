//go:build !windows

package automation

import (
	"errors"
	"os"
	"syscall"

	"github.com/monyskow/metis/internal/metisrun"
)

// lockFile takes the lock on an open file, or fails when it is taken. Every
// process that inherits the file holds the lock too, so it is free only after
// the last of them has ended or closed it.
func lockFile(file *os.File) error {
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return &os.PathError{Op: "lock", Path: file.Name(), Err: err}
	}
	return nil
}

// lockExclusive takes the lock on an open file for this process. The error is
// errLocked when another process has it.
func lockExclusive(file *os.File) error {
	err := lockFile(file)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errLocked
	}
	return err
}

// addGroup notes the process group of a metis run that has just started.
func (n *runningRun) addGroup(pid int) error {
	// The number alone is worth noting: with the lock held it is most likely
	// still the group of this run.
	n.Group = pid
	var err error
	n.LeaderStart, err = metisrun.LeaderStart(pid)
	return err
}
