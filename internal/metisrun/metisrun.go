// Package metisrun runs one `metis run` process for metis-automation, limits
// its time and ends it together with its DuckDB processes. RunCommand does the
// same for another program.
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
	"sync/atomic"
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

	// Output gets stdout and stderr of metis run, or nil. After a write
	// error it gets nothing more; the run goes on, and Run returns the error
	// with the result.
	Output io.Writer

	// Inherit is an open file that every process of the run gets on macOS and
	// Linux, or nil. An flock on it is held as long as any of them lives, also
	// when this process is killed. To let go of it, the caller closes the
	// file: an unlock would take the lock away from the run too. On Windows it
	// is ignored, because there no process of the run outlives this one.
	Inherit *os.File

	// Started gets the process id of metis run right after its start, or is
	// nil. On macOS and Linux this is also the id of its process group. The
	// number is not used again before Started returns, even when metis run has
	// already ended. A stop and the timeout wait for Started, so it must be
	// quick.
	Started func(pid int)
}

// Result is the outcome of one run.
type Result struct {
	State State
	// ExitCode is the exit code of metis run. It has a meaning only when
	// metis run ended by itself, not when it was killed or never started.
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
// Other runs of this process go on. A run that ended before it was asked to is
// StateOK or StateFailed. When ctx is already cancelled, nothing is started
// and the state is StateStopped.
//
// With an error and an empty State there was no run. With an error and a State
// the run has ended, but something went wrong around it: the request to end
// failed, its output could not be passed on, or a process of it may be left.
//
// On Windows the first call changes this process for good: it joins a job
// object that ends every process it starts from then on when it exits, however
// it exits, and it gets a console if it has none.
func Run(ctx context.Context, opt Options) (Result, error) {
	if len(opt.Scripts) == 0 {
		// metis run without scripts runs all of the workspace.
		return Result{}, errors.New("no scripts to run")
	}
	out := &outputWriter{target: opt.Output}
	result, err := runProcess(ctx, command(opt, out), out, opt.Timeout, opt.Started)
	if err != nil {
		err = fmt.Errorf("metis run: %w", err)
	}
	return result, err
}

// CommandOptions describe one run of a program that is not metis.
type CommandOptions struct {
	// Command is the program and its arguments. A program without a slash is
	// looked up on the PATH, a relative path starts at Dir. There is no shell.
	Command []string
	Dir     string        // the folder it runs in
	Env     []string      // NAME=value, added to the environment of this process
	Timeout time.Duration // counted from the start; 0 = no limit
	Output  io.Writer     // as in Options
}

// RunCommand runs a program to its end, with the results and errors of Run. A
// stop and a timeout end it as they end metis run: with a request, and after
// stopGrace with a kill. What it started and left running is killed when it has
// ended, also after a success.
//
// Both work only once the program has started. The start itself has no limit: it
// hangs as long as the disk of Dir or of the program does not answer.
func RunCommand(ctx context.Context, opt CommandOptions) (Result, error) {
	if len(opt.Command) == 0 {
		return Result{}, errors.New("no command to run")
	}
	out := &outputWriter{target: opt.Output}
	cmd := exec.Command(opt.Command[0], opt.Command[1:]...)
	cmd.Dir = opt.Dir
	cmd.Env = append(cmd.Environ(), opt.Env...)
	prepare(cmd, out)
	return runProcess(ctx, cmd, out, opt.Timeout, nil)
}

// prepare sets what every process of this package needs.
func prepare(cmd *exec.Cmd, out *outputWriter) {
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = outputDelay
	isolate(cmd)
}

// runProcess is Run for a prepared cmd, whose output goes to out. started may be
// nil.
func runProcess(ctx context.Context, cmd *exec.Cmd, out *outputWriter, timeout time.Duration, started func(pid int)) (Result, error) {
	if err := setUpOnce(); err != nil {
		return Result{}, fmt.Errorf("prepare for a process: %w", err)
	}
	result := Result{Start: time.Now()}
	if ctx.Err() != nil {
		result.State, result.ExitCode, result.End = StateStopped, -1, result.Start
		return result, nil
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start: %w", err)
	}
	tree, err := trackProcesses(cmd.Process)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return Result{}, fmt.Errorf("track the processes: %w", err)
	}
	if started != nil {
		started(cmd.Process.Pid)
	}

	state, runErr := supervise(ctx, cmd, tree, timeout)
	leftoverErr := tree.killLeftovers()
	result.State = state
	result.End = time.Now()
	result.ExitCode = cmd.ProcessState.ExitCode()
	return result, errors.Join(runErr, out.writeError(), leftoverErr)
}

func command(opt Options, out *outputWriter) *exec.Cmd {
	args := []string{"run", "-w", opt.Workspace}
	if opt.Env != "" {
		args = append(args, "-env", opt.Env)
	}
	args = append(args, "--")
	args = append(args, opt.Scripts...)

	cmd := exec.Command(opt.Metis, args...)
	prepare(cmd, out)
	if opt.Inherit != nil {
		inherit(cmd, opt.Inherit)
	}
	return cmd
}

// outputWriter passes the output of metis run on to target, which may be nil.
// It never fails, so a full disk does not end the run: metis run keeps a log of
// its own.
//
// It also hides an *os.File from exec, which would hand the file itself to
// metis run. With a pipe instead, metis run cannot print another line once this
// process is dead, and ends there.
type outputWriter struct {
	target io.Writer
	failed atomic.Pointer[error] // the first write error
}

func (w *outputWriter) Write(p []byte) (int, error) {
	if w.target == nil || w.failed.Load() != nil {
		return len(p), nil
	}
	n, err := w.target.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.failed.Store(&err)
	}
	return len(p), nil
}

func (w *outputWriter) writeError() error {
	if err := w.failed.Load(); err != nil {
		return fmt.Errorf("pass on the output: %w", *err)
	}
	return nil
}

// supervise waits until the process of cmd, usually metis run, has ended, by itself or because of ctx or
// the timeout, and returns how it ended.
func supervise(ctx context.Context, cmd *exec.Cmd, tree *processTree, timeout time.Duration) (State, error) {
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
		stateIfNotOK, err = end(cmd, tree, exited, StateTimedOut)
	case <-ctx.Done():
		stateIfNotOK, err = end(cmd, tree, exited, StateStopped)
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
	return fmt.Errorf("wait for the end: %w", err)
}

// end asks metis run to end and kills it when it is still there after
// stopGrace, or at once when it cannot be asked. It returns the state of a run
// that did not finish its work: requested, or StateFailed when metis run had
// ended before it was asked.
func end(cmd *exec.Cmd, tree *processTree, exited <-chan error, requested State) (State, error) {
	askErr := tree.askToEnd()
	if errors.Is(askErr, os.ErrProcessDone) {
		return StateFailed, <-exited
	}
	if askErr == nil {
		select {
		case err := <-exited:
			return requested, err
		case <-time.After(stopGrace):
		}
	} else {
		askErr = fmt.Errorf("ask to end: %w", askErr)
	}
	// This ends metis run only; killLeftovers ends its DuckDB processes.
	killErr := cmd.Process.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	if killErr != nil {
		killErr = fmt.Errorf("kill: %w", killErr)
	}
	return requested, errors.Join(askErr, killErr, <-exited)
}
