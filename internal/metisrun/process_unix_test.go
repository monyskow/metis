//go:build !windows

package metisrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// childProcesses returns the process ids of the running children of pid.
func childProcesses(t *testing.T, pid int) []int {
	t.Helper()
	list, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,stat=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	var children []int
	for line := range strings.Lines(string(list)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] != strconv.Itoa(pid) || strings.HasPrefix(fields[2], "Z") {
			continue
		}
		child, err := strconv.Atoi(fields[0])
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
	}
	return children
}

// isRunning reports whether the process exists and is not a zombie.
func isRunning(t *testing.T, pid int) bool {
	t.Helper()
	// ps exits with 1 when there is no such process.
	stat, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	state := strings.TrimSpace(string(stat))
	return state != "" && !strings.HasPrefix(state, "Z")
}

func suspend(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
}

// killGroupAfterTest ends the run that a killed stand-in for metis-automation
// left behind, also when the test fails.
func killGroupAfterTest(t *testing.T, group int) {
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
}

// lockedFile creates a file and holds an flock on it.
func lockedFile(path string) (*os.File, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return file, syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// isLocked reports whether a process holds an flock on the file.
func isLocked(t *testing.T, path string) bool {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err != nil
}

// After a SIGKILL of metis-automation the lock is the only sign of a run whose
// metis run is gone and whose DuckDB goes on.
func TestInheritedLockOutlivesParents(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		path := filepath.Join(t.TempDir(), "lock")
		automation, out, metisPID, duckdbPID := startAutomation(t, nil, metis, newWorkspace(t), "1h", path)
		if group, err := syscall.Getpgid(duckdbPID); err != nil || group != metisPID {
			t.Errorf("process group of DuckDB %d, %v; want the id of metis run, %d", group, err, metisPID)
		}

		if err := automation.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = automation.Wait()
		if err := syscall.Kill(metisPID, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "end of metis run", out, func() bool { return !isRunning(t, metisPID) })
		// Long enough for a DuckDB that ends with its parent to be gone.
		time.Sleep(300 * time.Millisecond)
		if !isRunning(t, duckdbPID) {
			t.Fatal("DuckDB ended with metis run")
		}
		if !isLocked(t, path) {
			t.Error("the lock is free while DuckDB is running")
		}

		if err := syscall.Kill(-metisPID, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "free lock after the end of the group", out, func() bool { return !isLocked(t, path) })
	})
}

// A run that goes on must not keep the lock of another one that has ended.
func TestInheritedLockIsNotShared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	lock, err := lockedFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	locked := startSlowRunWith(t, os.Args[0], 0, lock)
	other := startSlowRun(t, os.Args[0], 0)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if !isLocked(t, path) {
		t.Error("the lock is free while its run goes on")
	}
	locked.stop()
	locked.checkEnded(t, StateStopped)
	waitUntil(t, "free lock after the end of its run", locked.out, func() bool { return !isLocked(t, path) })
	if !isRunning(t, other.metisPID) {
		t.Error("the other run has ended, so it shows nothing")
	}
}

// leaderStart fails the test when the start cannot be read.
func leaderStart(t *testing.T, pid int) string {
	t.Helper()
	start, err := LeaderStart(pid)
	if err != nil {
		t.Fatal(err)
	}
	return start
}

func TestLeaderStart(t *testing.T) {
	// On Linux the name of the program stands before the start.
	oddName := filepath.Join(t.TempDir(), "a) R 1 (b c")
	if err := os.Symlink(os.Args[0], oddName); err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, program := range []string{os.Args[0], oddName, oddName} {
		process := exec.Command(program, "stand-in-duckdb")
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = process.Process.Kill()
			_ = process.Wait()
		})
		pid := process.Process.Pid
		start := leaderStart(t, pid)
		for _, earlier := range starts {
			if start == earlier {
				t.Errorf("two processes started at %s", start)
			}
		}
		starts = append(starts, start)

		// Linux counts in steps of 10 ms. This also keeps the starts apart.
		time.Sleep(50 * time.Millisecond)
		if again := leaderStart(t, pid); again != start {
			t.Errorf("start %s, later %s", start, again)
		}
		if err := process.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "end of the process", &output{}, func() bool { return !isRunning(t, pid) })
		if zombie := leaderStart(t, pid); zombie != start {
			t.Errorf("start %s, as a zombie %s", start, zombie)
		}
		_ = process.Wait()
		if gone, err := LeaderStart(pid); !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("start of a process that is gone: %q, %v; want %v", gone, err, os.ErrProcessDone)
		}
	}
}

// The caller notes the start of metis run in Started, also when the run is over
// at once.
func TestLeaderStartInStarted(t *testing.T) {
	var start string
	var startErr error
	_, err := Run(context.Background(), Options{
		Metis: os.Args[0], Workspace: newWorkspace(t), Scripts: []string{okScript},
		Started: func(pid int) {
			waitUntil(t, "end of metis run", &output{}, func() bool { return !isRunning(t, pid) })
			start, startErr = LeaderStart(pid)
		},
	})
	if err != nil || startErr != nil || start == "" {
		t.Errorf("start %q, %v; error of the run %v", start, startErr, err)
	}
}

// leftRun is a run that nothing looks after any more. Its processes have the
// note open. metis run is a child of the test and not an orphan, so that the
// test can reap it: in a container nothing else may do that.
type leftRun struct {
	metis       *exec.Cmd
	group       int // also the process id of metis run
	leaderStart string
	duckdbPID   int
	note        string
}

func leaveRun(t *testing.T, metis string) leftRun {
	t.Helper()
	path := filepath.Join(t.TempDir(), "note with spaces.jsonl")
	note, err := lockedFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = note.Close() }()
	out := &output{}
	cmd := command(Options{
		Metis: metis, Workspace: newWorkspace(t), Scripts: []string{slowScript}, Inherit: note,
	}, &outputWriter{target: out})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() })
	killGroupAfterTest(t, group) // runs before the Wait
	return leftRun{
		metis: cmd, group: group, leaderStart: leaderStart(t, group),
		duckdbPID: slowEngine(t, group, out), note: path,
	}
}

// killLeader ends metis run and leaves DuckDB alone in the group.
func (r leftRun) killLeader(t *testing.T) {
	t.Helper()
	if err := r.metis.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The error is the kill, or that DuckDB still has the output open.
	_ = r.metis.Wait()
	if start, err := LeaderStart(r.group); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("metis run is still there: %q, %v", start, err)
	}
	if !isRunning(t, r.duckdbPID) {
		t.Fatal("DuckDB ended with metis run")
	}
}

// checkGone checks that the whole run has ended at the moment EndLeftover
// returned, and that its lock is free.
func (r leftRun) checkGone(t *testing.T) {
	t.Helper()
	for _, pid := range []int{r.group, r.duckdbPID} {
		if isRunning(t, pid) {
			t.Errorf("process %d is still running", pid)
		}
	}
	if isLocked(t, r.note) {
		t.Error("the note is still locked")
	}
}

// checkNotProven checks that EndLeftover refused, and that DuckDB goes on.
func (r leftRun) checkNotProven(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrNotProven) {
		t.Errorf("error %v, want %v", err, ErrNotProven)
	}
	// Long enough for a signal to show.
	time.Sleep(100 * time.Millisecond)
	if !isRunning(t, r.duckdbPID) {
		t.Error("DuckDB was ended")
	}
}

// openFile keeps a file open until the test ends, as the caller of EndLeftover
// does with the note.
func openFile(t *testing.T, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
}

// endLeftover is EndLeftover for a caller that waits for it, so every signal is
// allowed.
func endLeftover(group int, leaderStart, note string) error {
	return EndLeftover(group, leaderStart, note, func(kill func()) bool {
		kill()
		return true
	})
}

// A caller that has stopped waiting must be able to prevent every later signal,
// also to a run that is proven.
func TestEndLeftoverRefusedKill(t *testing.T) {
	run := leaveRun(t, os.Args[0])
	begin := time.Now()
	err := EndLeftover(run.group, run.leaderStart, run.note, func(func()) bool { return false })
	if !errors.Is(err, errKillRefused) || errors.Is(err, ErrNotProven) {
		t.Errorf("error %v, want %v", err, errKillRefused)
	}
	if took := time.Since(begin); took > endWait/2 {
		t.Errorf("took %s", took)
	}
	// Long enough for a signal to show.
	time.Sleep(100 * time.Millisecond)
	if !isRunning(t, run.group) || !isRunning(t, run.duckdbPID) {
		t.Error("the run was ended")
	}
}

func TestEndLeftover(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		t.Run("leader and DuckDB", func(t *testing.T) {
			run := leaveRun(t, metis)
			// The start of the leader is enough, so the note is not needed.
			if err := endLeftover(run.group, run.leaderStart, filepath.Join(t.TempDir(), "missing")); err != nil {
				t.Error(err)
			}
			run.checkGone(t)
		})
		t.Run("DuckDB alone", func(t *testing.T) {
			run := leaveRun(t, metis)
			openFile(t, run.note)
			run.killLeader(t)
			if err := endLeftover(run.group, run.leaderStart, run.note); err != nil {
				t.Error(err)
			}
			run.checkGone(t)
			if err := endLeftover(run.group, run.leaderStart, run.note); err != nil {
				t.Errorf("a run that has already ended: %v", err)
			}
		})
	})
}

func TestEndLeftoverNotProven(t *testing.T) {
	run, other := leaveRun(t, os.Args[0]), leaveRun(t, os.Args[0])
	// Open in this process, but not in the group that is asked about.
	openFile(t, other.note)

	for _, start := range []string{"", other.leaderStart, run.leaderStart + "0"} {
		run.checkNotProven(t, endLeftover(run.group, start, run.note))
	}
	// The system would cut this number down to the group of the run.
	run.checkNotProven(t, endLeftover(run.group+1<<32, run.leaderStart, run.note))
	run.checkNotProven(t, endLeftover(-run.group, run.leaderStart, run.note))

	run.killLeader(t)
	run.checkNotProven(t, endLeftover(run.group, run.leaderStart, other.note))
	run.checkNotProven(t, endLeftover(run.group, run.leaderStart, filepath.Join(t.TempDir(), "missing")))
	if !isRunning(t, other.group) || !isRunning(t, other.duckdbPID) {
		t.Error("the other run was ended")
	}
}

func TestEndLeftoverRefusesNumbers(t *testing.T) {
	for _, group := range []int{0, 1, -1, -2, 1 << 32, 1<<32 + 1, syscall.Getpgrp()} {
		// No proof either, so that a mistake here cannot end other programs. The
		// text tells that the number alone was the reason.
		err := endLeftover(group, "no such start", filepath.Join(t.TempDir(), "missing"))
		if !errors.Is(err, ErrNotProven) || !strings.Contains(err.Error(), "never signalled") {
			t.Errorf("group %d: error %v, want a refusal of the number", group, err)
		}
	}
}

// In a container the first process may never reap the run. Zombies hold
// nothing, so they must not look like a run that does not end.
func TestEndLeftoverIgnoresZombies(t *testing.T) {
	process := exec.Command(os.Args[0], "stand-in-duckdb")
	isolate(process)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	pid := process.Process.Pid
	begin := time.Now()
	// It stays as a zombie, because nothing waits for it before the cleanup.
	if err := endLeftover(pid, leaderStart(t, pid), "unused"); err != nil {
		t.Error(err)
	}
	if took := time.Since(begin); took > endWait/2 {
		t.Errorf("took %s", took)
	}
	if isRunning(t, pid) {
		t.Error("the process is still running")
	}
	if err := endLeftover(pid, "no such start", "unused"); err != nil {
		t.Errorf("a group of zombies only: %v", err)
	}
}
