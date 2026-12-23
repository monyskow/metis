// Package metisrun runs one `metis run` process for metis-automation, limits
// its time and ends it together with its DuckDB processes.
package metisrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const (
	// stopGrace is the time between asking metis run to end and killing it.
	// metis run gives DuckDB up to 5 seconds (WaitDelay in internal/engine)
	// and then writes the report.
	stopGrace = 10 * time.Second

	// outputDelay bounds the wait for the end of the output after metis run
	// has exited, in case a process it left behind keeps the pipe open.
	outputDelay = 2 * time.Second
)

// State is how a run ended.
type State string

// The states of a run that has ended, named as in docs/automation.md.
const (
	StateOK       State = "ok"
	StateFailed   State = "failed"
	StateTimedOut State = "timed out"
	StateStopped  State = "stopped"
)

// Options describe one run.
type Options struct {
	Metis     string        // the metis program, see Find
	Workspace string        // workspace folder
	Scripts   []string      // at least one; metis run orders them by number
	Env       string        // picks sources.<env>.sql; "" for sources.sql
	Timeout   time.Duration // 0 = no limit

	// Output gets stdout and stderr of metis run, or nil. A write error
	// ends metis run at the next line it prints.
	Output io.Writer

	// started gets the process id of metis run. Tests use it to look at
	// the process tree.
	started func(pid int)
}

// Result is the outcome of one run.
type Result struct {
	State State
	// ExitCode is the exit code of metis run. It has a meaning only when
	// metis run ended by itself, not when it was killed.
	ExitCode int
	Start    time.Time
	End      time.Time
}

// setUpOnce prepares this process before its first run.
var setUpOnce = sync.OnceValue(setUp)

// Find returns the path of the metis program: the one in the folder of the
// running program, otherwise the one on the PATH.
func Find() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	return findIn(filepath.Dir(self))
}

func findIn(dir string) (string, error) {
	name := "metis"
	if runtime.GOOS == "windows" {
		name = "metis.exe"
	}
	inDir, dirErr := exec.LookPath(filepath.Join(dir, name))
	if dirErr == nil {
		return inDir, nil
	}
	onPath, pathErr := exec.LookPath(name)
	if pathErr == nil {
		return onPath, nil
	}
	return "", fmt.Errorf("%s is neither in the folder %s (%w) nor on the PATH (%w)",
		name, dir, errors.Unwrap(dirErr), errors.Unwrap(pathErr))
}

// Run starts metis run and returns when it has ended. Cancelling ctx stops the
// run. A stop and a timeout first ask metis run to end, so that it still
// writes its report, and kill it with its DuckDB processes after stopGrace.
// Other runs of this process go on. A run that finished its work before the
// request reached it is StateOK.
//
// With an error and an empty State metis run did not start. With an error and
// a State the run has ended, but not as it should: the request to end failed,
// or its output could not be passed on.
//
// On Windows the first call changes this process for good: it joins a job
// object that ends every process it starts from then on when it exits, however
// it exits, and it gets a console if it has none.
func Run(ctx context.Context, opt Options) (Result, error) {
	if len(opt.Scripts) == 0 {
		// metis run without scripts runs all of the workspace.
		return Result{}, errors.New("no scripts to run")
	}
	if err := setUpOnce(); err != nil {
		return Result{}, fmt.Errorf("prepare for metis run: %w", err)
	}
	cmd := command(opt)
	result := Result{Start: time.Now()}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start metis run: %w", err)
	}
	if opt.started != nil {
		opt.started(cmd.Process.Pid)
	}

	var runErr error
	result.State, runErr = supervise(ctx, cmd, opt.Timeout)
	killLeftovers(cmd.Process.Pid)
	result.End = time.Now()
	result.ExitCode = cmd.ProcessState.ExitCode()
	return result, runErr
}

func command(opt Options) *exec.Cmd {
	args := []string{"run", "-w", opt.Workspace}
	if opt.Env != "" {
		args = append(args, "-env", opt.Env)
	}
	args = append(args, "--")
	args = append(args, opt.Scripts...)

	cmd := exec.Command(opt.Metis, args...)
	output := opt.Output
	if output == nil {
		output = io.Discard
	}
	// The wrapper hides an *os.File from exec, which would hand the file
	// itself to metis run. With a pipe instead, metis run cannot print
	// another line once this process is dead, and ends there.
	cmd.Stdout = struct{ io.Writer }{output}
	cmd.Stderr = cmd.Stdout
	cmd.WaitDelay = outputDelay
	isolate(cmd)
	return cmd
}

// supervise waits until metis run has ended, by itself or because of ctx or
// the timeout, and returns how it ended.
func supervise(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) (State, error) {
	exited := make(chan error, 1)
	go func() { exited <- waitFor(cmd) }()

	var timedOut <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timedOut = timer.C
	}

	var err error
	stateIfNotOK := StateFailed
	select {
	case err = <-exited:
	case <-timedOut:
		stateIfNotOK = StateTimedOut
		err = end(cmd, exited)
	case <-ctx.Done():
		stateIfNotOK = StateStopped
		err = end(cmd, exited)
	}
	if cmd.ProcessState.Success() {
		return StateOK, err
	}
	return stateIfNotOK, err
}

// waitFor waits for metis run. A bad exit code is not an error here: it is
// part of the result.
func waitFor(cmd *exec.Cmd) error {
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if err == nil || errors.As(err, &exitErr) {
		return nil
	}
	return fmt.Errorf("output of metis run: %w", err)
}

// end asks metis run to end and kills it when it is still there after
// stopGrace, or at once when it cannot be asked.
func end(cmd *exec.Cmd, exited <-chan error) error {
	askErr := askToEnd(cmd)
	if askErr == nil {
		select {
		case err := <-exited:
			return err
		case <-time.After(stopGrace):
		}
	} else {
		askErr = fmt.Errorf("ask metis run to end: %w", askErr)
	}
	// This ends metis run only; killLeftovers ends its DuckDB processes.
	killErr := cmd.Process.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	if killErr != nil {
		killErr = fmt.Errorf("kill metis run: %w", killErr)
	}
	return errors.Join(askErr, killErr, <-exited)
}
