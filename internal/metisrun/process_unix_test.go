//go:build !windows

package metisrun

import (
	"os/exec"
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

// A metis run that something else kills leaves DuckDB behind (docs/automation.md,
// "Killing a publish"). The next run of the task must not meet it.
func TestRunKilledFromOutside(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		run := startSlowRun(t, metis, time.Hour)
		if err := syscall.Kill(run.metisPID, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		run.checkEnded(t, StateFailed)
	})
}
