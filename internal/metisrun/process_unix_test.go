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
