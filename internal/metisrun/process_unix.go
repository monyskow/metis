//go:build !windows

package metisrun

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// leftoverWait bounds the wait for killed processes to disappear. They can
// stay as zombies for good, for example in a container whose first process
// does not reap them.
const leftoverWait = 2 * time.Second

// setUp has nothing to do: signals need no console, and there are no job
// objects.
func setUp() error { return nil }

// isolate puts metis run into a process group of its own. DuckDB inherits it,
// so a kill can reach both. It also keeps CTRL+C in a terminal away from the
// run: only metis-automation gets it and decides.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// askToEnd sends SIGTERM to metis run only. metis run ends DuckDB itself and
// reports the script as cancelled; a DuckDB that got the signal too could end
// first and look like a failed script.
func askToEnd(cmd *exec.Cmd) error {
	err := cmd.Process.Signal(syscall.SIGTERM)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// killLeftovers kills what is left of the process group of a metis run that
// has exited, and waits until it is gone: DuckDB holds the lock on its file
// until then, and the next run would fail on it. Something is left when metis
// run was killed or crashed, or when a script started a program in the
// background; on Windows the job object of metis run ends those too.
func killLeftovers(pid int) {
	deadline := time.Now().Add(leftoverWait)
	// The error means that no process is left to signal.
	for syscall.Kill(-pid, syscall.SIGKILL) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}
