//go:build !windows

package metisrun

import (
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

// inherit gives file to metis run. It arrives there without close-on-exec, so
// DuckDB and everything else metis run starts gets it too.
func inherit(cmd *exec.Cmd, file *os.File) {
	cmd.ExtraFiles = []*os.File{file}
}

// processTree is metis run and every process it started.
type processTree struct {
	metis *os.Process
}

func trackProcesses(metis *os.Process) (*processTree, error) {
	return &processTree{metis: metis}, nil
}

// askToEnd sends SIGTERM to metis run only. metis run ends DuckDB itself and
// reports the script as cancelled; a DuckDB that got the signal too could end
// first and look like a failed script. The error is os.ErrProcessDone when
// metis run has already ended.
func (t *processTree) askToEnd() error {
	return t.metis.Signal(syscall.SIGTERM)
}

// killLeftovers kills what is left of the process group of a metis run that
// has exited, and waits until it is gone: DuckDB holds the lock on its file
// until then, and the next run would fail on it. Something is left when metis
// run was killed or crashed, or when a script started a program in the
// background.
func (t *processTree) killLeftovers() error {
	deadline := time.Now().Add(leftoverWait)
	// The error means that no process is left to signal. Running out of time
	// is not reported: only zombies survive SIGKILL that long, and they hold
	// nothing.
	for syscall.Kill(-t.metis.Pid, syscall.SIGKILL) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}
