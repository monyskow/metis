//go:build windows

package metisrun

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// childProcesses returns the process ids of the running children of pid.
func childProcesses(t *testing.T, pid int) []int {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	var children []int
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		child := int(entry.ProcessID)
		if int(entry.ParentProcessID) == pid && isRunning(t, child) {
			children = append(children, child)
		}
	}
	return children
}

// isRunning reports whether the process exists and has not ended.
func isRunning(t *testing.T, pid int) bool {
	t.Helper()
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(process) }()
	event, err := windows.WaitForSingleObject(process, 0)
	return err == nil && event == uint32(windows.WAIT_TIMEOUT)
}

var ntSuspendProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtSuspendProcess")

func suspend(t *testing.T, pid int) {
	t.Helper()
	process, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(process) }()
	if status, _, _ := ntSuspendProcess.Call(uintptr(process)); status != 0 {
		t.Fatalf("NtSuspendProcess: status %#x", status)
	}
}

// startDetachedAutomation starts the stand-in for metis-automation without a
// console, like a Windows service.
func startDetachedAutomation(t *testing.T, metis, workspace string, timeout time.Duration) (automation *exec.Cmd, out *output, metisPID, duckdbPID int) {
	t.Helper()
	withoutConsole := &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	return startAutomation(t, withoutConsole, metis, workspace, timeout.String())
}

// killGroupAfterTest does nothing: the job object of the killed stand-in ends
// its run.
func killGroupAfterTest(*testing.T, int) {}

// lockedFile is for macOS and Linux only: no run gets a file on Windows.
func lockedFile(string) (*os.File, error) { return nil, errors.ErrUnsupported }

// waitUntilGone fails unless the processes end within two seconds. Windows does
// not end the processes of a closed job at once.
func waitUntilGone(t *testing.T, pids ...int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for _, pid := range pids {
		for isRunning(t, pid) {
			if time.Now().After(deadline) {
				t.Errorf("process %d is still running", pid)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// CTRL+BREAK needs a console, and a service has none.
func TestStopWithoutConsole(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		workspace := newWorkspace(t)
		automation, out, metisPID, duckdbPID := startDetachedAutomation(t, metis, workspace, testTimeout)
		if err := automation.Wait(); err != nil {
			t.Fatalf("stand-in for metis-automation: %v; output:\n%s", err, out)
		}
		if want := "result timed out, exit code 130, error <nil>"; !strings.Contains(out.String(), want) {
			t.Errorf("no %q in the output:\n%s", want, out)
		}
		waitUntilGone(t, metisPID, duckdbPID)
		checkCancelledReport(t, workspace)
	})
}

// Nothing in metis-automation runs after a kill, so only its job object can
// end the run.
func TestKilledAutomationEndsRun(t *testing.T) {
	forEachMetis(t, func(t *testing.T, metis string) {
		automation, _, metisPID, duckdbPID := startDetachedAutomation(t, metis, newWorkspace(t), time.Hour)
		if err := automation.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = automation.Wait()
		waitUntilGone(t, metisPID, duckdbPID)
	})
}
