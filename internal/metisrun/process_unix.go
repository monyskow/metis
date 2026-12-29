//go:build !windows

package metisrun

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// leftoverWait bounds the wait for killed processes to disappear. They can
// stay as zombies for good, for example in a container whose first process
// does not reap them.
const leftoverWait = 2 * time.Second

// endWait bounds the wait of EndLeftover for killed processes to end. It leaves
// zombies out, so it can wait longer: a DuckDB with a lot of memory needs a
// moment to give it back.
const endWait = 10 * time.Second

// ErrNotProven is the error of EndLeftover for a process group that may belong
// to another program. It got no signal.
var ErrNotProven = errors.New("not proven to be the noted run")

// errKillRefused is the error of killProven when the caller of EndLeftover wants
// no signal any more.
var errKillRefused = errors.New("no signal is wanted any more")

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

// EndLeftover ends a run that outlived the process that started it: with
// SIGKILL, metis run and DuckDB both. group is the process id that
// Options.Started got, leaderStart is what LeaderStart returned for it, and note
// is the path of the file in Options.Inherit.
//
// The number of the group can belong to another program by now. So a signal is
// sent only when the leader still has the noted start, or when the leader is
// gone and a process in the group has the note open. This process may have the
// note open too.
//
// Every signal goes through guard, which calls kill and returns true, or returns
// false when no signal may be sent any more. EndLeftover then returns an error at
// once. It can hang on the disk of the note, and guard lets a caller that no
// longer waits for it make sure that nothing is signalled later. kill never blocks.
//
// Without an error no process is running in the group any more, also when the run
// had already ended before. With ErrNotProven nothing was signalled. With
// another error the group got SIGKILL, or refused it, and is still there.
func EndLeftover(group int, leaderStart, note string, guard func(kill func()) bool) error {
	if err := checkGroupNumber(group); err != nil {
		return err
	}
	signalled := false
	for deadline := time.Now().Add(endWait); ; time.Sleep(10 * time.Millisecond) {
		err := killProven(group, leaderStart, note, guard)
		if errors.Is(err, errKillRefused) {
			return err
		}
		if err == nil {
			signalled = true
		}
		// Looked up after an error too: the run can end by itself during the check.
		members, listErr := liveMembers(group)
		if listErr == nil && len(members) == 0 {
			return nil
		}
		// After a signal a missing proof is no surprise: a process that is
		// ending closes its files before it is gone.
		if !signalled && errors.Is(err, ErrNotProven) {
			return err
		}
		if time.Now().After(deadline) {
			// %v, because ErrNotProven would say that nothing was signalled.
			return fmt.Errorf("process group %d is still running %s after the first SIGKILL (processes %v, last error: %v)",
				group, endWait, members, errors.Join(err, listErr))
		}
	}
}

// checkGroupNumber refuses the numbers that must never be signalled, whatever
// the proof says. For kill, -0 is the own group and -1 is every process.
func checkGroupNumber(group int) error {
	switch {
	case group <= 1:
		return fmt.Errorf("process group %d is never signalled: %w", group, ErrNotProven)
	case group > math.MaxInt32:
		// The system would use only the lower 32 bits, which are another group.
		return fmt.Errorf("process group %d is never signalled, the number is too large: %w", group, ErrNotProven)
	case group == syscall.Getpgrp():
		return fmt.Errorf("process group %d is never signalled, it is the own one: %w", group, ErrNotProven)
	}
	return nil
}

// killProven sends SIGKILL to the group right after it was proven to be the
// noted run. EndLeftover sends no signal in any other way.
func killProven(group int, leaderStart, note string, guard func(kill func()) bool) error {
	if err := proveGroup(group, leaderStart, note); err != nil {
		return fmt.Errorf("process group %d is %w: %w", group, ErrNotProven, err)
	}
	var err error
	if !guard(func() { err = syscall.Kill(-group, syscall.SIGKILL) }) {
		return fmt.Errorf("kill process group %d: %w", group, errKillRefused)
	}
	if err != nil {
		return fmt.Errorf("kill process group %d: %w", group, err)
	}
	return nil
}

// proveGroup returns nil only when the group is the noted run, and otherwise
// what is missing.
func proveGroup(group int, leaderStart, note string) error {
	start, err := LeaderStart(group)
	if err == nil {
		// Another leader means that the noted group is gone: the system gives
		// its number to no new process while the group has any process left.
		if start != leaderStart {
			return fmt.Errorf("its leader started at %q, the noted one at %q", start, leaderStart)
		}
		return nil
	}
	if !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	members, err := liveMembers(group)
	if err != nil {
		return err
	}
	open, err := anyHasOpen(group, members, note)
	if err != nil {
		return fmt.Errorf("its leader is gone, and who has %s open is not known: %w", note, err)
	}
	if !open {
		return fmt.Errorf("its leader is gone, and none of its processes has %s open", note)
	}
	return nil
}
